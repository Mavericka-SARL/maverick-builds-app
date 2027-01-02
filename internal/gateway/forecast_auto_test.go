package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
)

// Forecasts that run by themselves (stage 4 of
// docs/ADVISOR_FORECASTING_PLAN.md) on the sales demo: one definition
// started by the developers' API, a rule's dashboard button, a schedule, a
// workflow's "Run forecast" step and a Forecast widget gives the same job;
// what happens when each ends (saved as its person, the workflow moved on,
// the rule's run ended, the rules waiting for a finished forecast started);
// a failed forecast, one whose data changed while it ran (warned, saved as it is), the revision copy, the method
// settings' log, and the forecasts measured against actuals.

// unitsDef is a definition forecasting EMEA's units two quarters ahead,
// saved into target when save.
func (d *serviceDemo) unitsDef(save bool) map[string]any {
	def := map[string]any{"grid_id": d.gridID, "forecast": map[string]any{
		"metric_ids": []string{d.metric["units"]}, "filter_dimension_ids": []string{d.geoDim},
		"default_filters": map[string][]string{d.geoDim: {"EMEA"}},
		"horizon":         2, "max_horizon": 4, "method_ids": []string{"seasonal_naive", "auto_ets"}, "auto_selection": true,
		"levels":       []int{80},
		"destinations": []any{map[string]any{"label": "Target", "source_metric_id": d.metric["units"], "metric_id": d.metric["target"]}},
	}}
	if save {
		def["save"] = map[string]any{"destination": 0}
	}
	return def
}

// answerNext plays the engine for the next job: it reads the job's series
// as the job's person and answers Q3 and Q4 for each (auto_ets 10 and 20,
// the seasonal baseline 11 and 21), or fails it. between, if any, runs after
// the read and before the answer (the data changing while it runs).
func (d *serviceDemo) answerNext(t *testing.T, fail bool, between func()) string {
	t.Helper()
	jobID, grant := d.claim("fc-1")
	job, err := services.NewStore(d.pool).Get(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if fail {
		if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant,
			map[string]any{"status": "failed", "error_code": "too_little_history", "error": "too little history"}); status != http.StatusOK {
			t.Fatalf("fail: %d %v", status, out)
		}
		return jobID
	}
	var in services.ForecastInput
	if err := json.Unmarshal(job.Input, &in); err != nil {
		t.Fatal(err)
	}
	_, read, _ := d.read(jobID, grant, map[string]any{"grid_id": in.Target.GridID, "metric_ids": []string{in.Target.MetricID}, "filters": in.Target.Filters})
	series := []any{}
	for _, s := range read.Series {
		series = append(series, map[string]any{"key": s.Key, "selected": "auto_ets",
			"forecasts": map[string]any{"auto_ets": map[string]any{"mean": []float64{10, 20}, "lo": map[string]any{"80": []float64{5, 15}},
				"hi": map[string]any{"80": []float64{15, 25}}}, "seasonal_naive": map[string]any{"mean": []float64{11, 21}}}})
	}
	if between != nil {
		between()
	}
	result := map[string]any{"kind": "forecast",
		"time":       map[string]any{"dimension_id": d.periodDim, "cutoff": "Q2", "periods": []map[string]string{{"code": "Q3"}, {"code": "Q4"}}},
		"series":     series,
		"methods":    []map[string]string{{"id": "auto_ets", "version": "test"}, {"id": "seasonal_naive", "version": "test"}},
		"provenance": map[string]any{"read_etag": read.ETag, "engine_version": "test"}}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": result}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	return jobID
}

// followedUp waits for a job's follow-up to be done, and returns the job.
func (d *serviceDemo) followedUp(t *testing.T, jobID string) *services.Job {
	t.Helper()
	store := services.NewStore(d.pool)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		job, err := store.Get(context.Background(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.FollowUpState == "done" || job.FollowUpState == "failed" {
			return job
		}
	}
	t.Fatalf("job %s: its follow-up was not done", jobID)
	return nil
}

func (d *serviceDemo) userID(sub string) string {
	var id string
	if err := d.pool.QueryRow(context.Background(), `SELECT id::text FROM identity.user WHERE keycloak_sub = $1`, sub).Scan(&id); err != nil {
		d.t.Fatal(err)
	}
	return id
}

// workflowDef makes and publishes a workflow of steps in the demo's revision.
func (d *serviceDemo) workflowDef(name string, steps []map[string]any) string {
	d.t.Helper()
	def := d.call("POST", "/api/developer/workflows?application_id="+d.appID+"&revision_id="+d.revID, d.dev,
		map[string]any{"name": name, "trigger_event": "manual"})
	id := idOf(def)
	d.call("PATCH", "/api/developer/workflows/"+id, d.dev, map[string]any{"steps": steps})
	d.call("POST", "/api/developer/workflows/"+id+"/publish", d.dev, nil)
	return id
}

func forecastStep(def map[string]any, routes map[string]string) map[string]any {
	return map[string]any{"id": "fc", "name": "Forecast", "type": "forecast", "forecast": def, "routes": routes}
}

var reviewStep = map[string]any{"id": "review", "name": "Review the forecast", "type": "task",
	"assignee_roles": []string{"business_admin"}, "routes": map[string]string{"next": "end-completed"}}

// Requirements: AUT-01, AUT-03, TRG-01
func TestForecastAutomation(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	widgetID := d.forecastWidgetDemo(t) // the engine is running, with its library
	def := d.unitsDef(true)
	devID := d.userID(d.dev)

	// What a rule may not do.
	if status, raw := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Loop", "trigger_type": "forecast_finished",
		"action": "forecast", "forecast": def}); status != http.StatusBadRequest {
		t.Errorf("a forecast_finished rule that forecasts: %d %s, want 400", status, raw)
	}
	bad := d.unitsDef(true)
	bad["save"] = map[string]any{"destination": 3}
	if status, raw := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Bad", "trigger_type": "manual",
		"action": "forecast", "forecast": bad}); status != http.StatusBadRequest {
		t.Errorf("a destination the forecast does not have: %d %s, want 400", status, raw)
	}

	// Rules waiting for a finished forecast of this grid start a workflow.
	notify := d.workflowDef("Forecast done", []map[string]any{{"id": "n", "name": "Tell", "type": "notification",
		"notification": map[string]any{"recipient_type": "requester", "subject": "Forecast", "message": "done"}, "routes": map[string]string{"next": "end-completed"}}})
	finished := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "On forecast", "trigger_type": "forecast_finished",
		"source_grid_id": d.gridID, "workflow_def_id": notify, "workflow_name": "Forecast done"}))

	// 1. The developers' API.
	status, api := d.widgetReq("POST", "/api/forecasting/runs", d.dev, def)
	if status != http.StatusCreated || api["trigger_type"] != "api" {
		t.Fatalf("api: %d %v", status, api)
	}
	if status, _ := d.widgetReq("POST", "/api/forecasting/runs", d.westRep, def); status != http.StatusForbidden {
		t.Errorf("a business user on the developers' API: %d, want 403", status)
	}
	// 2. A rule's dashboard button, pressed by Wes: it runs as Wes.
	rule := d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Forecast EMEA", "trigger_type": "manual",
		"action": "forecast", "forecast": def})
	if rule["action"] != "forecast" || rule["saved_by"] != devID {
		t.Errorf("the rule: %v", rule)
	}
	status, pressed := d.widgetReq("POST", "/api/automation/trigger/"+idOf(rule), d.westRep, map[string]any{})
	if status != http.StatusOK || pressed["service_job_id"] == nil {
		t.Fatalf("button: %d %v", status, pressed)
	}
	// 3. A schedule: no person, so the developer who saved it.
	d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Monthly forecast", "trigger_type": "schedule",
		"cron_expr": "0 6 1 * *", "action": "forecast", "forecast": def})
	ws := workflow.NewStore(d.pool)
	rules, err := ws.ListAutomationRules(ctx, d.appID, d.revID)
	if err != nil {
		t.Fatal(err)
	}
	var scheduled *workflow.Execution
	for _, r := range rules {
		if r.Name == "Monthly forecast" {
			if scheduled, err = ws.TriggerScheduledRule(ctx, *r, time.Now().Truncate(time.Minute), "test"); err != nil {
				t.Fatalf("schedule: %v", err)
			}
		}
	}
	// 4. A workflow's "Run forecast" step, then a person reviews.
	wf := d.workflowDef("Forecast and review", []map[string]any{forecastStep(def, map[string]string{"done": "review"}), reviewStep})
	start := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Start review", "trigger_type": "manual",
		"workflow_def_id": wf, "workflow_name": "Forecast and review"}))
	started := d.call("POST", "/api/automation/trigger/"+start, d.dev, map[string]any{})
	instance := started["instance_id"].(string)
	var stepJob string
	if err := d.pool.QueryRow(ctx, `SELECT COALESCE(service_job_id::text, '') FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'fc'`,
		instance).Scan(&stepJob); err != nil || stepJob == "" {
		t.Fatalf("the step's forecast: %q %v", stepJob, err)
	}
	// 5. The Forecast widget, as Wes, with the same choices.
	status, widgetRun := d.widgetReq("POST", "/api/dashboard-widgets/"+widgetID+"/forecast/runs", d.westRep, map[string]any{
		"metric_id": d.metric["units"], "horizon": 2, "filters": map[string][]string{d.geoDim: {"EMEA"}},
		"methods": []string{"seasonal_naive", "auto_ets"}})
	if status != http.StatusCreated {
		t.Fatalf("widget: %d %v", status, widgetRun)
	}

	// The same job from each of the five callers.
	jobs := map[string]string{"api": idOf(api), "manual": pressed["service_job_id"].(string), "schedule": scheduled.ServiceJobID,
		"workflow": stepJob, "widget": idOf(widgetRun)}
	store := services.NewStore(d.pool)
	var first []byte
	for caller, id := range jobs {
		job, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if job.TriggerType != caller {
			t.Errorf("%s's job says it was started by %q", caller, job.TriggerType)
		}
		if first == nil {
			first = job.Input
		} else if !jsonEqual(first, job.Input) {
			t.Errorf("%s's job asks the engine for another forecast:\n%s\n%s", caller, job.Input, first)
		}
	}
	for caller, who := range map[string]string{"api": devID, "manual": d.westRepID, "schedule": devID, "workflow": devID, "widget": d.westRepID} {
		if job, _ := store.Get(ctx, jobs[caller]); job.RequestedBy != who {
			t.Errorf("%s's job runs as %s, want %s", caller, job.RequestedBy, who)
		}
	}

	// The engine answers all five; what follows each.
	for range jobs {
		d.answerNext(t, false, nil)
	}
	for _, caller := range []string{"api", "manual", "schedule", "workflow"} {
		job := d.followedUp(t, jobs[caller])
		if job.FollowUpState != "done" || !strings.HasPrefix(job.FollowUpNote, "Saved ") {
			t.Errorf("%s: follow-up %s %q", caller, job.FollowUpState, job.FollowUpNote)
		}
		var fu forecastFollowUp
		_ = json.Unmarshal(job.FollowUp, &fu)
		if want := map[bool]string{true: "saved", false: "started"}[caller == "schedule"]; fu.RunAsReason != want {
			t.Errorf("%s runs as the %s person, want %s", caller, fu.RunAsReason, want)
		}
		var actor, via, auditCaller string
		if err := d.pool.QueryRow(ctx, `SELECT actor_user_id::text, metadata->>'via', metadata->>'caller' FROM audit.audit_event
			WHERE metadata->>'forecast_job' = $1`, job.ID).Scan(&actor, &via, &auditCaller); err != nil || via != "forecast" || auditCaller != caller || actor != job.RequestedBy {
			t.Errorf("%s's save in the audit log: actor %s via %q caller %q (%v)", caller, actor, via, auditCaller, err)
		}
	}
	if job, _ := store.Get(ctx, jobs["widget"]); job.FollowUpState != "" || job.Applications != nil {
		t.Errorf("a widget's run is saved only by its person: %q %s", job.FollowUpState, job.Applications)
	}
	// Saved into target as the selected method's values.
	var q4 float64
	if err := d.pool.QueryRow(ctx, `SELECT value FROM runtime.fact_input WHERE revision_id = $1::uuid AND metric_id = $2::uuid
		AND dim_members->>$3 = 'Q4' ORDER BY entered_at DESC LIMIT 1`, d.revID, d.metric["target"], d.periodDim).Scan(&q4); err != nil || q4 != 20 {
		t.Errorf("target at Q4 = %v (%v), want auto_ets's 20", q4, err)
	}
	// The rule's run, the schedule's and the workflow moved on.
	for _, caller := range []string{"manual", "schedule"} {
		var st string
		if err := d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.execution WHERE service_job_id = $1::uuid`, jobs[caller]).Scan(&st); err != nil || st != "completed" {
			t.Errorf("%s rule's run: %q (%v)", caller, st, err)
		}
	}
	var decision, review string
	_ = d.pool.QueryRow(ctx, `SELECT COALESCE(decision, '') FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'fc'`, instance).Scan(&decision)
	_ = d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'review'`, instance).Scan(&review)
	if decision != "done" || review != "in_progress" {
		t.Errorf("the workflow: forecast step %q, review %q", decision, review)
	}
	// Four forecasts automation started ended: four runs of the rule waiting.
	var n int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.execution WHERE rule_id = $1::uuid`, finished).Scan(&n)
		if n >= 4 {
			break
		}
	}
	if n != 4 {
		t.Errorf("forecast_finished started its workflow %d times, want 4", n)
	}

	// Saved forecasts against actuals: Q3's actual units arrive.
	var key map[string]string
	if err := d.pool.QueryRow(ctx, `SELECT input->'target'->'filters' IS NOT NULL FROM service.job WHERE id = $1::uuid`, jobs["api"]).Scan(new(bool)); err != nil {
		t.Fatal(err)
	}
	_, cells := d.gridCells(d.dev)
	_ = cells
	key = map[string]string{d.geoDim: "UK", d.prodDim: "LAPTOP", d.periodDim: "Q3"}
	d.call("POST", "/api/cells", d.dev, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "metric_id": d.metric["units"],
		"dim_codes": key, "value": 12})
	acc := d.call("GET", "/api/forecasting/accuracy?model_id="+d.modelID, d.dev, nil)
	runs := acc["runs"].([]any)
	if len(runs) != 4 {
		t.Fatalf("accuracy runs: %d %v", len(runs), acc)
	}
	measured := func(run any) map[string]any {
		r := run.(map[string]any)
		if r["error"] != nil {
			t.Fatalf("accuracy of %v: %v", r["job_id"], r["error"])
		}
		return r["measurement"].(map[string]any)
	}
	m := measured(runs[0])
	if periods := m["periods"].([]any); len(periods) == 0 || periods[0] != "Q3" {
		t.Errorf("periods with actuals: %v", m["periods"])
	}
	sel := m["methods"].(map[string]any)["selected"].(map[string]any)
	if sel["values"].(float64) < 1 || sel["wape"] == nil || sel["coverage"] == nil {
		t.Errorf("the selected values' accuracy: %v", sel)
	}
	at := runs[0].(map[string]any)["measured_at"]
	again := d.call("GET", "/api/forecasting/accuracy?model_id="+d.modelID, d.dev, nil)
	if got := again["runs"].([]any)[0].(map[string]any)["measured_at"]; got != at {
		t.Errorf("unchanged actuals measured again: %v then %v", at, got)
	}
	if methods := acc["methods"].([]any); len(methods) < 3 {
		t.Errorf("accuracy by method: %v", methods)
	}
	if status, _ := d.widgetReq("GET", "/api/forecasting/accuracy?model_id="+d.modelID, d.westRep, nil); status != http.StatusForbidden {
		t.Errorf("a business user reads accuracy: %d, want 403", status)
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// A failed forecast takes its step's "failed" route, or fails the run; one
// whose data changed while it ran is run again, and saved then.
func TestForecastAutomationFailures(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	d.forecastWidgetDemo(t)
	def := d.unitsDef(true)

	wf := d.workflowDef("Forecast or fail", []map[string]any{forecastStep(def, map[string]string{"done": "review"}), reviewStep})
	start := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Go", "trigger_type": "manual",
		"workflow_def_id": wf, "workflow_name": "Forecast or fail"}))
	instance := d.call("POST", "/api/automation/trigger/"+start, d.dev, map[string]any{})["instance_id"].(string)
	job := d.followedUp(t, d.answerNext(t, true, nil))
	if job.FollowUpState != "failed" || !strings.Contains(job.FollowUpNote, "too little history") {
		t.Errorf("follow-up of a failed forecast: %s %q", job.FollowUpState, job.FollowUpNote)
	}
	var st, decision, exec string
	_ = d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.workflow_instance WHERE id = $1::uuid`, instance).Scan(&st)
	_ = d.pool.QueryRow(ctx, `SELECT COALESCE(decision, '') FROM workflow.workflow_step WHERE instance_id = $1::uuid AND step_def_id = 'fc'`, instance).Scan(&decision)
	_ = d.pool.QueryRow(ctx, `SELECT status::text FROM workflow.execution WHERE instance_id = $1::uuid`, instance).Scan(&exec)
	if st != "failed" || decision != "failed" || exec != "failed" {
		t.Errorf("no failed route: instance %q, step %q, rule run %q", st, decision, exec)
	}

	// The data changes while the forecast runs: checked again before the save,
	// told in its note and record, and saved as it is, once; its record says
	// when it read the data, ran and in what revision.
	status, api := d.widgetReq("POST", "/api/forecasting/runs", d.dev, def)
	if status != http.StatusCreated {
		t.Fatalf("api: %d %v", status, api)
	}
	changed := func() {
		d.call("POST", "/api/cells", d.dev, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "metric_id": d.metric["units"],
			"dim_codes": map[string]string{d.geoDim: "UK", d.prodDim: "LAPTOP", d.periodDim: "Q1"}, "value": 4242})
	}
	ran := d.followedUp(t, d.answerNext(t, false, changed))
	var apps []map[string]any
	_ = json.Unmarshal(ran.Applications, &apps)
	if ran.FollowUpState != "done" || !strings.HasPrefix(ran.FollowUpNote, "Saved ") || !strings.Contains(ran.FollowUpNote, "has changed since the engine read it") ||
		len(apps) != 1 || apps[0]["data_changed_since_read"] != "yes" {
		t.Fatalf("a forecast whose data changed while it ran: %s %q, %d saves", ran.FollowUpState, ran.FollowUpNote, len(apps))
	}
	if ran.DataReadAt == nil || ran.StartedAt == nil || ran.FinishedAt == nil || ran.DataReadAt.Before(*ran.StartedAt) || ran.FinishedAt.Before(*ran.DataReadAt) {
		t.Errorf("its times: started %v, read %v, finished %v", ran.StartedAt, ran.DataReadAt, ran.FinishedAt)
	}
	if apps[0]["revision_id"] != d.revID || apps[0]["revision"] == "" || apps[0]["data_read_at"] != ran.DataReadAt.UTC().Format(time.RFC3339) {
		t.Errorf("its save's record: %v", apps[0])
	}
	if n := countJobs(t, d, "rerun."+ran.ID); n != 0 {
		t.Errorf("it was run again: %d jobs", n)
	}

	// The engine is not running: a button pressed is told now, a schedule's
	// forecast waits for it.
	if _, err := d.pool.Exec(ctx, `DELETE FROM platform.service_worker`); err != nil {
		t.Fatal(err)
	}
	rule := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Press", "trigger_type": "manual",
		"action": "forecast", "forecast": def}))
	if status, out := d.widgetReq("POST", "/api/automation/trigger/"+rule, d.westRep, map[string]any{}); status != http.StatusServiceUnavailable {
		t.Errorf("a button with the engine stopped: %d %v, want 503", status, out)
	}
}

// A new revision's copy of a forecast rule and of a "Run forecast" step
// forecasts from the copy's own grid, metrics and dimensions.
func TestForecastAutomationRevisionCopy(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	d.forecastWidgetDemo(t)
	def := d.unitsDef(true)
	d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Forecast EMEA", "trigger_type": "manual", "action": "forecast", "forecast": def})
	d.workflowDef("Forecast and review", []map[string]any{forecastStep(def, map[string]string{"done": "review"}), reviewStep})
	newRev := idOf(d.call("POST", "/api/developer/revisions", d.dev, map[string]any{"name": "Copy", "source_revision_id": d.revID, "model_id": d.modelID}))

	inRev := func(table, id string) bool {
		var ok bool
		_ = d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.`+table+` WHERE id = $1::uuid AND revision_id = $2::uuid)`, id, newRev).Scan(&ok)
		return ok
	}
	check := func(what string, raw []byte) {
		var f forecastDef
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		cfg, err := parseForecastDef(raw)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !inRev("grid_def", f.GridID) {
			t.Errorf("%s reads grid %s, not the new revision's", what, f.GridID)
		}
		for _, id := range append(cfg.cfg.MetricIDs, cfg.cfg.Destinations[0].MetricID, cfg.cfg.Destinations[0].SourceMetricID) {
			if !inRev("metric_def", id) {
				t.Errorf("%s: metric %s is not the new revision's", what, id)
			}
		}
		for dim := range cfg.cfg.DefaultFilters {
			if !inRev("dimension_def", dim) {
				t.Errorf("%s: dimension %s is not the new revision's", what, dim)
			}
		}
	}
	var rule, steps []byte
	if err := d.pool.QueryRow(ctx, `SELECT forecast FROM workflow.automation_rule WHERE revision_id = $1::uuid AND name = 'Forecast EMEA'`, newRev).Scan(&rule); err != nil {
		t.Fatal(err)
	}
	check("the rule", rule)
	if err := d.pool.QueryRow(ctx, `SELECT steps->0->'forecast' FROM workflow.workflow_def WHERE revision_id = $1::uuid AND name = 'Forecast and review'`, newRev).Scan(&steps); err != nil {
		t.Fatal(err)
	}
	check("the step", steps)
}

// A model's method settings are its own whichever revision is live, and
// each change is in the log: before and after, by whom, the revision then.
// Requirements: LIB-01, LIB-02
func TestForecastMethodSettingLog(t *testing.T) {
	d := setupServiceDemo(t)
	d.forecastWidgetDemo(t)
	put := func(body map[string]any) {
		if status, out := d.widgetReq("PUT", "/api/forecasting/library/auto_ets?model_id="+d.modelID, d.dev, body); status != http.StatusOK {
			t.Fatalf("put: %d %v", status, out)
		}
	}
	put(map[string]any{"enabled": false})
	put(map[string]any{"enabled": false}) // no change: not logged
	put(map[string]any{"enabled": true, "pinned_version": "statsforecast==2.1.1"})
	lib := d.call("GET", "/api/forecasting/library?model_id="+d.modelID, d.dev, nil)
	changes := lib["changes"].([]any)
	if len(changes) != 2 {
		t.Fatalf("changes: %v", changes)
	}
	last := changes[0].(map[string]any)
	c := last["change"].(map[string]any)
	if c["method"] != "auto_ets" || c["enabled_before"] != "false" || c["enabled"] != "true" || c["pinned"] != "statsforecast==2.1.1" || last["by"] == "" {
		t.Errorf("the latest change: %v", last)
	}
	if c := changes[1].(map[string]any)["change"].(map[string]any); c["enabled_before"] != "true" || c["enabled"] != "false" {
		t.Errorf("the first change: %v", c)
	}
}

// countJobs is how many jobs carry the idempotency key key.
func countJobs(t *testing.T, d *serviceDemo, key string) int {
	t.Helper()
	var n int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.job WHERE idempotency_key = $1`, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
