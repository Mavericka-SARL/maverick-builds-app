package gateway

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// Workflow events (stage 8, G5): a rule watching a workflow fires when one of
// its events happens; a run that such a rule started raises none itself, so
// rules cannot set one another off; settings are checked.
// Requirements: TRG-01
func TestWorkflowEventTrigger(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	def := func(name string) string {
		var id string
		if err := d.pool.QueryRow(ctx, `
			INSERT INTO workflow.workflow_def (application_id, name, trigger_event, steps, status, published_at)
			VALUES ($1::uuid, $2, 'manual', $3::jsonb, 'published', now()) RETURNING id::text`, d.appID, name, wtStepsJSON).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	watched, started := def("Budget review"), def("Second look")
	for _, bad := range []map[string]any{
		{"trigger_type": "workflow_event", "trigger_config": map[string]any{"events": []string{"nope"}}},
		{"trigger_type": "grid_change", "trigger_config": map[string]any{"events": []string{"submitted"}}},
	} {
		body := map[string]any{"name": "Bad", "workflow_name": "Second look", "workflow_def_id": started}
		for k, v := range bad {
			body[k] = v
		}
		if status, raw := d.req("POST", "/api/automation/rules", d.dev, body); status != http.StatusBadRequest {
			t.Fatalf("bad settings %v: %d %s", bad, status, raw)
		}
	}
	rule := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Look again", "trigger_type": "workflow_event",
		"workflow_name": "Second look", "workflow_def_id": started,
		"trigger_config": map[string]any{"workflow_def_id": watched, "events": []string{"submitted"}}}))
	// A rule on the started workflow's submission: it must not fire for a run
	// another workflow-event rule started.
	chained := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Again and again", "trigger_type": "workflow_event",
		"workflow_name": "Budget review", "workflow_def_id": watched,
		"trigger_config": map[string]any{"workflow_def_id": started, "events": []string{"submitted"}}}))
	runs := func(rule string) int {
		var n int
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.execution WHERE rule_id = $1::uuid`, rule).Scan(&n)
		return n
	}
	if status, raw := d.req("POST", "/api/workflow/instances", d.westRep, map[string]any{"workflow_def_id": watched, "context": map[string]string{}}); status != http.StatusOK {
		t.Fatalf("start: %d %s", status, raw)
	}
	deadline := time.Now().Add(10 * time.Second)
	for runs(rule) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the rule did not fire on the run's start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	var secondLooks int
	_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.workflow_instance WHERE workflow_def_id = $1::uuid`, started).Scan(&secondLooks)
	time.Sleep(500 * time.Millisecond)
	if runs(rule) != 1 || secondLooks != 1 || runs(chained) != 0 {
		t.Fatalf("runs: the rule %d, second looks %d, the chained rule %d", runs(rule), secondLooks, runs(chained))
	}
	var cfg string
	_ = d.pool.QueryRow(ctx, `SELECT trigger_config::text FROM workflow.automation_rule WHERE id = $1::uuid`, rule).Scan(&cfg)
	if cfg == "{}" {
		t.Fatal("the trigger settings were not kept")
	}
	// A step past its due time: told once.
	overdue := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Late", "trigger_type": "workflow_event",
		"workflow_name": "Second look", "workflow_def_id": started,
		"trigger_config": map[string]any{"workflow_def_id": watched, "events": []string{"overdue"}}}))
	if _, err := d.pool.Exec(ctx, `UPDATE workflow.workflow_step SET due_at = now() - interval '1 hour'
		WHERE status = 'in_progress' AND instance_id IN (SELECT id FROM workflow.workflow_instance WHERE workflow_def_id = $1::uuid)`, watched); err != nil {
		t.Fatal(err)
	}
	store := workflow.NewStore(d.pool)
	if n := store.FireOverdueSteps(ctx); n != 1 {
		t.Fatalf("overdue steps told: %d", n)
	}
	deadline = time.Now().Add(10 * time.Second)
	for runs(overdue) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the overdue rule did not fire")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := store.FireOverdueSteps(ctx); n != 0 || runs(overdue) != 1 {
		t.Fatalf("an overdue step told twice: %d, runs %d", n, runs(overdue))
	}
}

// KPI thresholds (stage 8, G5): a rule fires when its comparison becomes
// true, not while it stays true, and not again within its cooldown.
// Requirements: TRG-01
func TestKPIThresholdTrigger(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	var wf string
	if err := d.pool.QueryRow(ctx, `
		INSERT INTO workflow.workflow_def (application_id, name, trigger_event, steps, status, published_at)
		VALUES ($1::uuid, 'Revenue review', 'manual', $2::jsonb, 'published', now()) RETURNING id::text`, d.appID, wtStepsJSON).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	cfg := func(threshold float64) map[string]any {
		return map[string]any{"metric_id": d.metric["revenue"], "slice": []map[string]string{{"dimension_id": d.geoDim, "code": "UK"}},
			"comparison": ">", "threshold": threshold, "cooldown_minutes": 60}
	}
	if status, raw := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Bad", "trigger_type": "kpi_threshold",
		"workflow_name": "Revenue review", "workflow_def_id": wf, "trigger_config": map[string]any{"metric_id": d.metric["revenue"], "comparison": "=="}}); status != http.StatusBadRequest {
		t.Fatalf("a bad comparison: %d %s", status, raw)
	}
	rule := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "UK revenue high", "trigger_type": "kpi_threshold",
		"workflow_name": "Revenue review", "workflow_def_id": wf, "trigger_config": cfg(1e15)}))
	log := logger.New("test")
	sctx := d.svc.h.scopeFor(ctx, d.pool)
	var c kpiConfig
	c.MetricID, c.Comparison, c.Threshold = d.metric["revenue"], ">", 0
	c.Slice = append(c.Slice, struct {
		DimensionID string `json:"dimension_id"`
		Code        string `json:"code"`
	}{d.geoDim, "UK"})
	var savedBy string
	_ = d.pool.QueryRow(ctx, `SELECT saved_by::text FROM workflow.automation_rule WHERE id = $1::uuid`, rule).Scan(&savedBy)
	var modelID string
	_ = d.pool.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id = $1::uuid`, d.revID).Scan(&modelID)
	value := func() float64 {
		v, err := d.svc.kpiValue(sctx, d.appID, modelID, savedBy, c)
		if err != nil {
			t.Fatalf("the KPI's value: %v", err)
		}
		return v
	}
	before := value()
	// Below the threshold: nothing.
	d.call("PATCH", "/api/automation/rules/"+rule, d.dev, map[string]any{"trigger_config": cfg(before + 1000)})
	runs := func() int {
		var n int
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.execution WHERE rule_id = $1::uuid`, rule).Scan(&n)
		return n
	}
	if n := d.svc.checkKPIThresholds(sctx, d.pool, log); n != 0 || runs() != 0 {
		t.Fatalf("fired below the threshold: %d, runs %d", n, runs())
	}
	// Above it: fires once.
	raise := func(by float64) {
		t.Helper()
		var cur float64
		_ = d.pool.QueryRow(ctx, `SELECT COALESCE((SELECT value FROM runtime.fact_input WHERE metric_id = $1::uuid AND source_ref IS NULL
			AND dim_members->>$2 = 'UK' AND dim_members->>$3 = 'LAPTOP' AND dim_members->>$4 = 'Q1' ORDER BY entered_at DESC LIMIT 1), 0)`,
			d.metric["revenue"], d.geoDim, d.prodDim, d.periodDim).Scan(&cur)
		want := value() + by
		if status, body := d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", cur+by); status != http.StatusOK {
			t.Fatalf("write: %d %s", status, body)
		}
		deadline := time.Now().Add(20 * time.Second)
		for value() != want {
			if time.Now().After(deadline) {
				t.Fatalf("the KPI stayed at %v, want %v", value(), want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	raise(5000)
	if n := d.svc.checkKPIThresholds(sctx, d.pool, log); n != 1 || runs() != 1 {
		t.Fatalf("crossing the threshold: fired %d, runs %d", n, runs())
	}
	// Still above: not again.
	if n := d.svc.checkKPIThresholds(sctx, d.pool, log); n != 0 || runs() != 1 {
		t.Fatalf("staying above: fired %d, runs %d", n, runs())
	}
	// Below, then above again within the cooldown: not again.
	raise(-10000)
	if n := d.svc.checkKPIThresholds(sctx, d.pool, log); n != 0 {
		t.Fatalf("falling below fired: %d", n)
	}
	raise(10000)
	if n := d.svc.checkKPIThresholds(sctx, d.pool, log); n != 0 || runs() != 1 {
		t.Fatalf("crossing again within the cooldown: fired %d, runs %d", n, runs())
	}
}
