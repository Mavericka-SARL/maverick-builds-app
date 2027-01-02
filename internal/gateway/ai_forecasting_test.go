package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
)

// The AI Developer and the forecasting and AI Advisor parts (stage 9 of
// docs/ADVISOR_FORECASTING_PLAN.md): through the real confirm route, a plan
// makes a forecast rule on a schedule, a KPI-threshold rule, a Forecast
// widget and a workflow with a "Run forecast" step in its draft revision.
// Their settings name the live revision's ids and are kept with the draft's;
// each is refused where the developer's own screens refuse it; a rule is
// saved by the developer who confirmed the plan.
// Requirements: AUT-01, DEV-01
func TestAIDeveloperForecasting(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	d.forecastWidgetDemo(t) // the engine is running, with its library
	devID := d.userID(d.dev)
	sess, err := aiassistant.NewChatStore(d.pool).CreateSession(ctx, d.appID, d.modelID, devID, "openai", "gpt-4o-mini")
	if err != nil {
		t.Fatal(err)
	}
	confirm := d.aiConfirmer(t, sess.ID)
	inDraft := func(table, id string) (draft string) {
		t.Helper()
		_ = d.pool.QueryRow(ctx, `SELECT COALESCE(revision_id::text, '') FROM `+table+` WHERE id = $1::uuid`, id).Scan(&draft)
		return
	}

	// A forecast rule on a schedule: in the draft, its grid the draft's,
	// saved by the developer.
	rule := confirm("create_automation_rule", map[string]any{"name": "Monthly forecast", "trigger_type": "schedule",
		"cron_expr": "0 6 5 * *", "action": "forecast", "forecast": d.unitsDef(true)})
	if rule.Status != "success" || !strings.Contains(rule.Result, "runs a forecast") {
		t.Fatalf("the forecast rule: %+v", rule)
	}
	var action, savedBy, grid, ruleRev string
	if err := d.pool.QueryRow(ctx, `SELECT action, COALESCE(saved_by::text, ''), forecast->>'grid_id', COALESCE(revision_id::text, '')
		FROM workflow.automation_rule WHERE id = $1::uuid`, rule.CreatedID).Scan(&action, &savedBy, &grid, &ruleRev); err != nil {
		t.Fatal(err)
	}
	if action != "forecast" || savedBy != devID || grid == d.gridID || inDraft("model.grid_def", grid) != ruleRev || ruleRev == d.revID {
		t.Fatalf("the rule as kept: action %s, saved by %s, grid %s (live %s) in %s, rule in %s", action, savedBy, grid, d.gridID,
			inDraft("model.grid_def", grid), ruleRev)
	}
	// Refused where the developer's route refuses: a finished forecast
	// that forecasts again; a destination it does not have.
	if s := confirm("create_automation_rule", map[string]any{"name": "Loop", "trigger_type": "forecast_finished",
		"action": "forecast", "forecast": d.unitsDef(true)}); s.Status != "failed" || !strings.Contains(s.Result, "starts a workflow") {
		t.Fatalf("a forecast_finished rule that forecasts: %+v", s)
	}
	bad := d.unitsDef(true)
	bad["save"] = map[string]any{"destination": 3}
	if s := confirm("create_automation_rule", map[string]any{"name": "Bad", "trigger_type": "manual", "action": "forecast", "forecast": bad}); s.Status != "failed" {
		t.Fatalf("a destination it does not have: %+v", s)
	}

	// A KPI threshold: its metric and dimension the draft's; a comparison
	// that is none refused.
	kpi := map[string]any{"metric_id": d.metric["units"], "slice": []map[string]string{{"dimension_id": d.geoDim, "code": "UK"}},
		"comparison": ">", "threshold": 1000, "cooldown_minutes": 60}
	s := confirm("create_automation_rule", map[string]any{"name": "UK units watch", "trigger_type": "kpi_threshold",
		"trigger_config": kpi, "action": "forecast", "forecast": d.unitsDef(false)})
	if s.Status != "success" {
		t.Fatalf("the KPI rule: %+v", s)
	}
	var kpiMetric string
	_ = d.pool.QueryRow(ctx, `SELECT trigger_config->>'metric_id' FROM workflow.automation_rule WHERE id = $1::uuid`, s.CreatedID).Scan(&kpiMetric)
	if kpiMetric == d.metric["units"] || inDraft("model.metric_def", kpiMetric) != ruleRev {
		t.Fatalf("the KPI's metric %s is not the draft's", kpiMetric)
	}
	kpi["comparison"] = "≥"
	if s := confirm("create_automation_rule", map[string]any{"name": "Bad KPI", "trigger_type": "kpi_threshold",
		"trigger_config": kpi, "action": "forecast", "forecast": d.unitsDef(false)}); s.Status != "failed" {
		t.Fatalf("a comparison that is none: %+v", s)
	}

	// A Forecast widget: a calculated destination refused, as the
	// designer refuses it; a good one kept with the draft's metrics.
	dash := confirm("create_dashboard", map[string]any{"name": "Forecast by AI"})
	if dash.Status != "success" {
		t.Fatalf("the dashboard: %+v", dash)
	}
	props := func(dest string) map[string]any {
		return map[string]any{"forecast": map[string]any{"metric_ids": []string{d.metric["units"]}, "horizon": 2, "max_horizon": 4,
			"auto_selection": true, "destinations": []any{map[string]any{"label": "Plan", "source_metric_id": d.metric["units"], "metric_id": dest}}}}
	}
	if s := confirm("add_dashboard_widget", map[string]any{"dashboard_id": dash.CreatedID, "widget_type": "forecast", "ref_id": d.gridID,
		"widget_props": props(d.metric["margin"])}); s.Status != "failed" {
		t.Fatalf("a calculated destination: %+v", s)
	}
	w := confirm("add_dashboard_widget", map[string]any{"dashboard_id": dash.CreatedID, "widget_type": "forecast", "ref_id": d.gridID,
		"widget_props": props(d.metric["target"])})
	if w.Status != "success" {
		t.Fatalf("the Forecast widget: %+v", w)
	}
	var dest string
	_ = d.pool.QueryRow(ctx, `SELECT widget_props->'forecast'->'destinations'->0->>'metric_id' FROM model.dashboard_widget WHERE id = $1::uuid`, w.CreatedID).Scan(&dest)
	if dest == d.metric["target"] || inDraft("model.metric_def", dest) != ruleRev {
		t.Fatalf("the widget's destination %s is not the draft's", dest)
	}

	// A workflow with a "Run forecast" step: its update says what the
	// developer's Validate would; publishing is refused until it fits.
	wf := confirm("create_workflow_def", map[string]any{"name": "Forecast and review", "trigger_event": "manual"})
	stepsWith := func(def map[string]any) []map[string]any {
		return []map[string]any{{"id": "f", "name": "Forecast units", "type": "forecast", "forecast": def, "routes": map[string]string{"done": "end-completed"}}}
	}
	if s := confirm("update_workflow_def", map[string]any{"workflow_def_id": wf.CreatedID, "steps": stepsWith(bad)}); s.Status != "success" ||
		!strings.Contains(s.Result, `Forecast step "Forecast units"`) {
		t.Fatalf("a forecast step that does not fit, saved as a draft: %+v", s)
	}
	if s := confirm("publish_workflow_def", map[string]any{"workflow_def_id": wf.CreatedID}); s.Status != "failed" || !strings.Contains(s.Result, "Forecast units") {
		t.Fatalf("published with a forecast step that does not fit: %+v", s)
	}
	confirm("update_workflow_def", map[string]any{"workflow_def_id": wf.CreatedID, "steps": stepsWith(d.unitsDef(true))})
	if s := confirm("publish_workflow_def", map[string]any{"workflow_def_id": wf.CreatedID}); s.Status != "success" {
		t.Fatalf("publishing a forecast step that fits: %+v", s)
	}

	// The rules as the AI Developer lists them.
	rules, err := aiassistant.NewToolExecutor(d.pool, d.modelID, ruleRev).Execute(ctx, "list_automation_rules", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(rules, "runs a forecast") || !strings.Contains(rules, `"comparison": ">"`) {
		t.Fatalf("the AI Developer's list: %v %s", err, rules)
	}
}

// aiStep is what a confirmed plan's step did.
type aiStep struct{ Status, Result, CreatedID string }

// aiConfirmer confirms one-step AI Developer plans of a session through the
// real confirm route, as the developer.
func (d *serviceDemo) aiConfirmer(t *testing.T, sessID string) func(tool string, params any) aiStep {
	pStore := aiassistant.NewProposalStore(d.pool)
	return func(tool string, params any) aiStep {
		t.Helper()
		raw, _ := json.Marshal(params)
		p, err := pStore.CreateProposal(context.Background(), sessID, []aiassistant.ProposalStep{{Tool: tool, Description: tool, Params: raw}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		status, body := d.req("POST", "/api/ai/sessions/"+sessID+"/proposals/"+p.ID+"/confirm", d.dev, nil)
		if status != http.StatusOK {
			t.Fatalf("confirm %s: %d %s", tool, status, body)
		}
		var out struct {
			Proposal struct {
				Steps []struct {
					Status    string `json:"status"`
					Result    string `json:"result"`
					CreatedID string `json:"created_id"`
				} `json:"steps"`
			} `json:"proposal"`
		}
		if err := json.Unmarshal(body, &out); err != nil || len(out.Proposal.Steps) != 1 {
			t.Fatalf("confirm %s: %s", tool, body)
		}
		st := out.Proposal.Steps[0]
		return aiStep{st.Status, st.Result, st.CreatedID}
	}
}
