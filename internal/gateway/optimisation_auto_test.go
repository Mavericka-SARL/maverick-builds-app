package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
)

// Optimisations in triggers and workflows (owner, 2026-12-30), as forecasts
// run there: a rule that runs an optimisation, pressed as a button and
// fired by a schedule, and a workflow's "Run optimisation" step start the
// same job from the same settings, as the person whose action started it (or
// the developer who saved it); the engine's plan is saved into its cells as
// them; the rule's run ends and the step goes on; the rules waiting for a
// finished optimisation start their workflow; a run with no plan saves
// nothing and takes the failed way; a rule fired by a finished optimisation
// cannot run one; and a new revision's rule names its own objects.
// Requirements: AUT-01, PLN-02
func TestOptimisationAutomation(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	catalogue := map[string]any{"engine": map[string]any{"version": "test"}, "methods": []any{}, "reconciliation": []any{},
		"optimisation": []map[string]any{{"id": "highs", "name": "HiGHS", "category": "optimisation", "version": "highspy==test+adapter.1"}}}
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": catalogue}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	devID := d.userID(d.dev)
	definition := map[string]any{
		"filters":   map[string][]string{d.geoDim: {"UK"}, d.periodDim: {"Q3", "Q4"}},
		"decision":  map[string]any{"metric_id": d.metric["target"], "lower": map[string]any{"value": 0}, "upper": map[string]any{"value": 100}},
		"objective": map[string]any{"sense": "maximise", "coefficient": map[string]any{"metric_id": d.metric["revenue"]}},
		"limits": []map[string]any{{"label": "Per quarter", "group_by": []string{d.periodDim}, "op": "<=",
			"bound": map[string]any{"value": 150}}},
		"solver": "highs", "time_limit_seconds": 10, "blank": "zero",
	}
	def := map[string]any{"grid_id": d.gridID, "definition": definition, "save": true}

	// What a rule may not do.
	if status, raw := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Loop", "trigger_type": "optimisation_finished",
		"action": "optimise", "optimisation": def}); status != http.StatusBadRequest {
		t.Errorf("an optimisation_finished rule that optimises: %d %s, want 400", status, raw)
	}
	calc := map[string]any{"grid_id": d.gridID, "save": true, "definition": map[string]any{
		"decision":  map[string]any{"metric_id": d.metric["margin"], "lower": map[string]any{"value": 0}},
		"objective": map[string]any{"sense": "maximise"}, "solver": "highs"}}
	if status, raw := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Bad", "trigger_type": "manual",
		"action": "optimise", "optimisation": calc}); status != http.StatusBadRequest {
		t.Errorf("an optimisation deciding a calculated metric: %d %s, want 400", status, raw)
	}

	// The rules waiting for a finished optimisation of this grid.
	notify := d.workflowDef("Plan made", []map[string]any{{"id": "n", "name": "Tell", "type": "notification",
		"notification": map[string]any{"recipient_type": "requester", "subject": "Plan", "message": "made"}, "routes": map[string]string{"next": "end-completed"}}})
	finished := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "On plan", "trigger_type": "optimisation_finished",
		"source_grid_id": d.gridID, "workflow_def_id": notify, "workflow_name": "Plan made"}))

	// 1. A rule's button, pressed by the developer.
	rule := d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Plan the UK", "trigger_type": "manual",
		"action": "optimise", "optimisation": def})
	if rule["action"] != "optimise" || rule["optimisation"] == nil || rule["saved_by"] != devID {
		t.Fatalf("the rule: %v", rule)
	}
	pressed := d.call("POST", "/api/automation/trigger/"+idOf(rule), d.dev, map[string]any{})
	manualJob, _ := pressed["service_job_id"].(string)
	if manualJob == "" {
		t.Fatalf("the button: %v", pressed)
	}
	// 2. A schedule on the 5th working day: no person, so the developer.
	d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Monthly plan", "trigger_type": "schedule",
		"cron_expr": "workday 5 06:00", "action": "optimise", "optimisation": def})
	ws := workflow.NewStore(d.pool)
	rules, err := ws.ListAutomationRules(ctx, d.appID, d.revID)
	if err != nil {
		t.Fatal(err)
	}
	var scheduled *workflow.Execution
	for _, r := range rules {
		if r.Name == "Monthly plan" {
			if scheduled, err = ws.TriggerScheduledRule(ctx, *r, time.Now().Truncate(time.Minute), "test"); err != nil {
				t.Fatalf("schedule: %v", err)
			}
		}
	}
	if scheduled == nil || scheduled.ServiceJobID == "" {
		t.Fatalf("the schedule's run: %+v", scheduled)
	}
	// 3. A workflow's "Run optimisation" step, then a person reviews.
	wf := d.workflowDef("Plan and review", []map[string]any{
		{"id": "opt", "name": "Plan", "type": "optimise", "optimisation": def, "routes": map[string]string{"done": "review"}},
		reviewStep})
	start := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Start planning", "trigger_type": "manual",
		"workflow_def_id": wf, "workflow_name": "Plan and review"}))
	instance := d.call("POST", "/api/automation/trigger/"+start, d.dev, map[string]any{})["instance_id"].(string)
	var stepJob string
	if err := d.pool.QueryRow(ctx, `SELECT COALESCE(service_job_id::text, '') FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'opt'`,
		instance).Scan(&stepJob); err != nil || stepJob == "" {
		t.Fatalf("the step's optimisation: %q %v", stepJob, err)
	}

	// The same job from each caller, as the developer.
	jobs := map[string]string{"manual": manualJob, "schedule": scheduled.ServiceJobID, "workflow": stepJob}
	store := services.NewStore(d.pool)
	var first []byte
	for caller, id := range jobs {
		job, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if job.Kind != "optimise" || job.TriggerType != caller || job.RequestedBy != devID {
			t.Errorf("%s's job: kind %s, caller %s, runs as %s", caller, job.Kind, job.TriggerType, job.RequestedBy)
		}
		if first == nil {
			first = job.Input
		} else if !jsonEqual(first, job.Input) {
			t.Errorf("%s's job asks the engine for another optimisation:\n%s\n%s", caller, job.Input, first)
		}
	}

	// The engine answers each with a plan of 15 in every cell.
	for range jobs {
		d.answerPlan(t, 15)
	}
	for caller, id := range jobs {
		job := d.followedUp(t, id)
		if job.FollowUpState != "done" || !strings.HasPrefix(job.FollowUpNote, "Saved the plan (optimal)") {
			t.Errorf("%s: follow-up %s %q", caller, job.FollowUpState, job.FollowUpNote)
		}
		var via, auditCaller, actor string
		if err := d.pool.QueryRow(ctx, `SELECT metadata->>'via', metadata->>'caller', actor_user_id::text FROM audit.audit_event
			WHERE metadata->>'optimisation_job' = $1`, id).Scan(&via, &auditCaller, &actor); err != nil ||
			via != "optimisation_automation" || auditCaller != caller || actor != devID {
			t.Errorf("%s's save in the audit log: via %q caller %q actor %s (%v)", caller, via, auditCaller, actor, err)
		}
	}
	var n int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.fact_input WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND value = 15`,
		d.revID, d.metric["target"]).Scan(&n); err != nil || n == 0 {
		t.Errorf("the plan's cells: %d (%v)", n, err)
	}
	for _, caller := range []string{"manual", "schedule"} {
		var st string
		if err := d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.execution WHERE service_job_id = $1::uuid`, jobs[caller]).Scan(&st); err != nil || st != "completed" {
			t.Errorf("%s rule's run: %q (%v)", caller, st, err)
		}
	}
	var decision, review string
	_ = d.pool.QueryRow(ctx, `SELECT COALESCE(decision, '') FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'opt'`, instance).Scan(&decision)
	_ = d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'review'`, instance).Scan(&review)
	if decision != "done" || review != "in_progress" {
		t.Errorf("the workflow: optimisation step %q, review %q", decision, review)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.execution WHERE rule_id = $1::uuid`, finished).Scan(&n)
		if n >= 3 {
			break
		}
	}
	if n != 3 {
		t.Errorf("optimisation_finished started its workflow %d times, want 3", n)
	}

	// A run with no plan: nothing saved, the rule's run failed, the
	// developer told.
	again := d.call("POST", "/api/automation/trigger/"+idOf(rule), d.dev, map[string]any{})["service_job_id"].(string)
	jobID, grant := d.claim("fc-1")
	if jobID != again {
		t.Fatalf("claimed %s, want %s", jobID, again)
	}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded",
		"result": map[string]any{"kind": "optimise", "status": "infeasible", "status_text": "No plan meets every limit and bound."}}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	job := d.followedUp(t, again)
	if job.FollowUpState != "failed" || !strings.Contains(job.FollowUpNote, "No plan meets every limit") {
		t.Errorf("an infeasible run's follow-up: %s %q", job.FollowUpState, job.FollowUpNote)
	}
	var st string
	_ = d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.execution WHERE service_job_id = $1::uuid`, again).Scan(&st)
	if st != "failed" {
		t.Errorf("an infeasible run's rule run: %q", st)
	}

	// A new revision's rule plans on its own grid, metrics and dimensions.
	newRev := idOf(d.call("POST", "/api/developer/revisions", d.dev, map[string]any{"name": "Copy", "source_revision_id": d.revID, "model_id": d.modelID}))
	var raw []byte
	if err := d.pool.QueryRow(ctx, `SELECT optimisation FROM workflow.automation_rule WHERE revision_id = $1::uuid AND name = 'Plan the UK'`, newRev).Scan(&raw); err != nil {
		t.Fatalf("the copy's rule: %v", err)
	}
	var cp struct {
		GridID     string `json:"grid_id"`
		Definition struct {
			Filters  map[string][]string `json:"filters"`
			Decision struct {
				MetricID string `json:"metric_id"`
			} `json:"decision"`
		} `json:"definition"`
	}
	_ = json.Unmarshal(raw, &cp)
	owns := func(table, id string) bool {
		var ok bool
		_ = d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.`+table+` WHERE id = $1::uuid AND revision_id = $2::uuid)`, id, newRev).Scan(&ok)
		return ok
	}
	ok := owns("grid_def", cp.GridID) && owns("metric_def", cp.Definition.Decision.MetricID) && len(cp.Definition.Filters) == 2
	for dim := range cp.Definition.Filters {
		ok = ok && owns("dimension_def", dim)
	}
	if !ok {
		t.Errorf("the copy's rule names another revision's objects: %s", raw)
	}
}

// answerPlan is the engine answering the next optimisation: it reads as the
// job's person and plans value in every cell it decides.
func (d *serviceDemo) answerPlan(t *testing.T, value float64) {
	t.Helper()
	jobID, grant := d.claim("fc-1")
	if jobID == "" {
		t.Fatal("no optimisation to answer")
	}
	raw, _ := servicesStoreGet(d, jobID)
	var in struct {
		GridID  string              `json:"grid_id"`
		Filters map[string][]string `json:"filters"`
	}
	_ = json.Unmarshal(raw, &in)
	status, read, _ := d.read(jobID, grant, map[string]any{"grid_id": in.GridID, "metric_ids": []string{d.metric["target"], d.metric["revenue"]},
		"empty_for": []string{d.metric["target"]}, "filters": in.Filters})
	if status != http.StatusOK {
		t.Fatalf("read: %d", status)
	}
	cells := []map[string]any{}
	for _, s := range read.Series {
		if s.Metric != d.metric["target"] {
			continue
		}
		for _, q := range in.Filters[d.periodDim] {
			cells = append(cells, map[string]any{"key": s.Key, "period": q, "before": nil, "after": value})
		}
	}
	result := map[string]any{"kind": "optimise", "status": "optimal", "status_text": "The best plan there is.",
		"decisions": map[string]any{"metric_id": d.metric["target"], "cells": cells}, "objective": map[string]any{"value": 100.0},
		"solver": map[string]any{"id": "highs", "version": "highspy==test+adapter.1"}, "time": map[string]any{"dimension_id": d.periodDim},
		"provenance": map[string]any{"read_etag": read.ETag, "engine_version": "test"}}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": result}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
}
