package modeltransfer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// A forecast that automation runs goes with the model (stage 4 of
// docs/ADVISOR_FORECASTING_PLAN.md): exported and imported into another
// tenant, a rule that runs a forecast and a workflow's "Run forecast" step
// read the importing tenant's grid, metrics and dimensions, and the rule
// runs as the developer who imported it when no person starts it. The
// workflow's other steps arrive as they were written.
func TestForecastsSurviveExportAndImport(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	forecast := `{"grid_id": "grid-demand", "save": {"destination": 0}, "forecast": {
	  "metric_ids": ["met-units"], "filter_dimension_ids": ["dim-geo"], "default_filters": {"dim-geo": ["DE"]},
	  "horizon": 2, "max_horizon": 4, "method_ids": ["auto_ets"], "auto_selection": true,
	  "destinations": [{"label": "Plan", "source_metric_id": "met-units", "metric_id": "met-plan", "fixed_members": {"dim-scn": "FC"}}]}}`
	pkg := decodePackage(t, `{
  "model_name": "Demand",
  "dimensions": [
    {"id": "dim-geo", "name": "Geography", "members": [{"id": "m-de", "code": "DE", "label": "Germany"}]},
    {"id": "dim-scn", "name": "Scenario", "members": [{"id": "m-fc", "code": "FC", "label": "Forecast"}]}],
  "metrics": [{"id": "met-units", "name": "Units", "is_input": true}, {"id": "met-plan", "name": "Planned units", "is_input": true}],
  "grids": [{"id": "grid-demand", "name": "Demand", "metrics": [{"metric_id": "met-units"}], "dimensions": [{"dimension_id": "dim-geo"}]}],
  "workflows": [{"id": "wf-fc", "name": "Forecast and review", "trigger_event": "manual", "steps": [
    {"id": "fc", "name": "Forecast", "type": "forecast", "forecast": `+forecast+`, "routes": {"done": "review"}},
    {"id": "review", "name": "Review", "type": "task", "assignee_roles": ["planner"], "routes": {"next": "end-completed"},
     "instructions": "Check grid_id stays as written"}]}],
  "automation_rules": [{"id": "rule-fc", "name": "Monthly forecast", "trigger_type": "manual", "workflow_name": "",
    "action": "forecast", "forecast": `+forecast+`}]
}`)
	type ids struct{ grid, units, plan, geo, scn string }
	idsIn := func(revID string) ids {
		t.Helper()
		var out ids
		q := func(sql, name string, dst *string) {
			if err := pool.QueryRow(ctx, sql, revID, name).Scan(dst); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		q(`SELECT id::text FROM model.grid_def WHERE revision_id = $1::uuid AND name = $2`, "Demand", &out.grid)
		q(`SELECT id::text FROM model.metric_def WHERE revision_id = $1::uuid AND name = $2`, "Units", &out.units)
		q(`SELECT id::text FROM model.metric_def WHERE revision_id = $1::uuid AND name = $2`, "Planned units", &out.plan)
		q(`SELECT id::text FROM model.dimension_def WHERE revision_id = $1::uuid AND name = $2`, "Geography", &out.geo)
		q(`SELECT id::text FROM model.dimension_def WHERE revision_id = $1::uuid AND name = $2`, "Scenario", &out.scn)
		return out
	}
	type def struct {
		GridID   string `json:"grid_id"`
		Forecast struct {
			MetricIDs          []string            `json:"metric_ids"`
			FilterDimensionIDs []string            `json:"filter_dimension_ids"`
			DefaultFilters     map[string][]string `json:"default_filters"`
			MethodIDs          []string            `json:"method_ids"`
			Destinations       []struct {
				SourceMetricID string            `json:"source_metric_id"`
				MetricID       string            `json:"metric_id"`
				FixedMembers   map[string]string `json:"fixed_members"`
			} `json:"destinations"`
		} `json:"forecast"`
	}
	check := func(what string, raw []byte, want ids) {
		t.Helper()
		var d def
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		f := d.Forecast
		if d.GridID != want.grid || len(f.MetricIDs) != 1 || f.MetricIDs[0] != want.units || f.FilterDimensionIDs[0] != want.geo ||
			len(f.DefaultFilters[want.geo]) != 1 || f.Destinations[0].SourceMetricID != want.units || f.Destinations[0].MetricID != want.plan ||
			f.Destinations[0].FixedMembers[want.scn] != "FC" || len(f.MethodIDs) != 1 || f.MethodIDs[0] != "auto_ets" {
			t.Errorf("%s = %s, want the ids %+v", what, raw, want)
		}
	}
	readBack := func(revID string) (rule []byte, action, savedBy string, steps []byte) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT forecast, action, COALESCE(saved_by::text, '') FROM workflow.automation_rule
			WHERE revision_id = $1::uuid AND name = 'Monthly forecast'`, revID).Scan(&rule, &action, &savedBy); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT steps FROM workflow.workflow_def WHERE revision_id = $1::uuid AND name = 'Forecast and review'`, revID).Scan(&steps); err != nil {
			t.Fatal(err)
		}
		return
	}
	stepForecast := func(steps []byte) ([]byte, string) {
		var all []map[string]json.RawMessage
		if err := json.Unmarshal(steps, &all); err != nil || len(all) != 2 {
			t.Fatalf("steps: %s", steps)
		}
		var note string
		_ = json.Unmarshal(all[1]["instructions"], &note)
		return all[0]["forecast"], note
	}

	appA, userA := tenantTarget(t, ctx, pool, "Tenant A")
	modelA, revA, err := importInto(ctx, pool, appA, userA, pkg)
	if err != nil {
		t.Fatalf("import into A: %v", err)
	}
	rule, action, savedBy, steps := readBack(revA)
	idsA := idsIn(revA)
	check("A's rule", rule, idsA)
	if action != "forecast" || savedBy != userA {
		t.Errorf("A's rule: action %q saved by %q, want forecast by %q", action, savedBy, userA)
	}
	fc, note := stepForecast(steps)
	check("A's step", fc, idsA)
	if note != "Check grid_id stays as written" {
		t.Errorf("a step that is not a forecast changed: %q", note)
	}

	exported, err := CollectExportWithOptions(ctx, pool, modelA, revA, "Revision 1", ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	appB, userB := tenantTarget(t, ctx, pool, "Tenant B")
	_, revB, err := importInto(ctx, pool, appB, userB, *exported)
	if err != nil {
		t.Fatalf("import of the export into B: %v", err)
	}
	rule, action, savedBy, steps = readBack(revB)
	idsB := idsIn(revB)
	check("B's rule", rule, idsB)
	if action != "forecast" || savedBy != userB {
		t.Errorf("B's rule: action %q saved by %q, want forecast by %q", action, savedBy, userB)
	}
	fc, _ = stepForecast(steps)
	check("B's step", fc, idsB)
}

// An Optimisation widget (D23) goes with the model: imported into one
// tenant, exported and imported into another, its grid is each tenant's
// own, and its definition names that tenant's metrics and dimensions, its
// filters keyed by its own dimensions, its limits grouped by them, and its
// narrowable dimensions its own. The accuracy destinations of a Forecast
// widget (D20) are pointed at the tenant's metrics too.
func TestOptimisationWidgetsSurviveExportAndImport(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	pkg := decodePackage(t, `{
  "model_name": "Demand",
  "dimensions": [
    {"id": "dim-geo", "name": "Geography", "members": [{"id": "m-de", "code": "DE", "label": "Germany"}]},
    {"id": "dim-month", "name": "Month", "members": [{"id": "m-jan", "code": "2027-01", "label": "January"}]}],
  "metrics": [{"id": "met-margin", "name": "Margin", "is_input": true}, {"id": "met-plan", "name": "Planned units", "is_input": true}],
  "grids": [{"id": "grid-plan", "name": "Plan", "metrics": [{"metric_id": "met-plan"}, {"metric_id": "met-margin"}],
    "dimensions": [{"dimension_id": "dim-geo"}, {"dimension_id": "dim-month"}]}],
  "dashboards": [{"id": "dash", "name": "Plan", "widgets": [
    {"widget_type": "optimisation", "ref_id": "grid-plan", "widget_props": {"optimisation": {
      "filter_dimension_ids": ["dim-geo"], "allow_limit_values": true, "definition": {
      "time_dimension_id": "dim-month", "filters": {"dim-geo": ["DE"]},
      "decision": {"metric_id": "met-plan", "lower": {"value": 0}, "upper": {"value": 100}},
      "objective": {"sense": "maximise", "coefficient": {"metric_id": "met-margin"}},
      "limits": [{"label": "Per month", "group_by": ["dim-month"], "op": "<=", "bound": {"value": 150}}],
      "solver": "highs", "time_limit_seconds": 30, "blank": "refuse"}}}},
    {"widget_type": "forecast", "ref_id": "grid-plan", "widget_props": {"forecast": {
      "metric_ids": ["met-plan"], "horizon": 2, "max_horizon": 4, "destinations": [],
      "accuracy": [{"kpi": "wape", "source_metric_id": "met-plan", "metric_id": "met-margin"}]}}}]}]
}`)
	type idsOf struct{ grid, plan, margin, geo, month string }
	ids := func(revID string) idsOf {
		t.Helper()
		var out idsOf
		for _, q := range []struct {
			sql, name string
			dst       *string
		}{
			{`SELECT id::text FROM model.grid_def WHERE revision_id = $1::uuid AND name = $2`, "Plan", &out.grid},
			{`SELECT id::text FROM model.metric_def WHERE revision_id = $1::uuid AND name = $2`, "Planned units", &out.plan},
			{`SELECT id::text FROM model.metric_def WHERE revision_id = $1::uuid AND name = $2`, "Margin", &out.margin},
			{`SELECT id::text FROM model.dimension_def WHERE revision_id = $1::uuid AND name = $2`, "Geography", &out.geo},
			{`SELECT id::text FROM model.dimension_def WHERE revision_id = $1::uuid AND name = $2`, "Month", &out.month},
		} {
			if err := pool.QueryRow(ctx, q.sql, revID, q.name).Scan(q.dst); err != nil {
				t.Fatalf("%s: %v", q.name, err)
			}
		}
		return out
	}
	check := func(who, revID string) {
		t.Helper()
		var props, fcProps []byte
		var refID string
		if err := pool.QueryRow(ctx, `SELECT w.widget_props, w.ref_id FROM model.dashboard_widget w
			JOIN model.dashboard_def d ON d.id = w.dashboard_id WHERE d.revision_id = $1::uuid AND w.widget_type = 'optimisation'`,
			revID).Scan(&props, &refID); err != nil {
			t.Fatalf("%s: the optimisation widget: %v", who, err)
		}
		if err := pool.QueryRow(ctx, `SELECT w.widget_props FROM model.dashboard_widget w
			JOIN model.dashboard_def d ON d.id = w.dashboard_id WHERE d.revision_id = $1::uuid AND w.widget_type = 'forecast'`,
			revID).Scan(&fcProps); err != nil {
			t.Fatalf("%s: the forecast widget: %v", who, err)
		}
		var root struct {
			Optimisation struct {
				FilterDimensionIDs []string        `json:"filter_dimension_ids"`
				Definition         json.RawMessage `json:"definition"`
			} `json:"optimisation"`
		}
		if err := json.Unmarshal(props, &root); err != nil {
			t.Fatal(err)
		}
		raw := root.Optimisation.Definition
		var d struct {
			GridID          string              `json:"grid_id"`
			TimeDimensionID string              `json:"time_dimension_id"`
			Filters         map[string][]string `json:"filters"`
			Decision        struct {
				MetricID string `json:"metric_id"`
			} `json:"decision"`
			Objective struct {
				Coefficient struct {
					MetricID string `json:"metric_id"`
				} `json:"coefficient"`
			} `json:"objective"`
			Limits []struct {
				GroupBy []string `json:"group_by"`
			} `json:"limits"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		want := ids(revID)
		if refID != want.grid || d.GridID != "" || d.TimeDimensionID != want.month || d.Decision.MetricID != want.plan ||
			d.Objective.Coefficient.MetricID != want.margin || len(d.Filters[want.geo]) != 1 || d.Filters[want.geo][0] != "DE" ||
			len(d.Limits) != 1 || len(d.Limits[0].GroupBy) != 1 || d.Limits[0].GroupBy[0] != want.month ||
			len(root.Optimisation.FilterDimensionIDs) != 1 || root.Optimisation.FilterDimensionIDs[0] != want.geo {
			t.Errorf("%s's optimisation widget names other objects: grid %s, %s (want %+v)", who, refID, props, want)
		}
		var fc struct {
			Forecast struct {
				Accuracy []struct {
					SourceMetricID string `json:"source_metric_id"`
					MetricID       string `json:"metric_id"`
				} `json:"accuracy"`
			} `json:"forecast"`
		}
		if err := json.Unmarshal(fcProps, &fc); err != nil {
			t.Fatal(err)
		}
		if len(fc.Forecast.Accuracy) != 1 || fc.Forecast.Accuracy[0].SourceMetricID != want.plan || fc.Forecast.Accuracy[0].MetricID != want.margin {
			t.Errorf("%s's forecast widget's accuracy destination names other metrics: %s (want %+v)", who, fcProps, want)
		}
	}
	appA, userA := tenantTarget(t, ctx, pool, "Tenant A")
	modelA, revA, err := importInto(ctx, pool, appA, userA, pkg)
	if err != nil {
		t.Fatalf("import into A: %v", err)
	}
	check("A", revA)
	exported, err := CollectExportWithOptions(ctx, pool, modelA, revA, "Revision 1", ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	appB, userB := tenantTarget(t, ctx, pool, "Tenant B")
	_, revB, err := importInto(ctx, pool, appB, userB, *exported)
	if err != nil {
		t.Fatalf("import of the export into B: %v", err)
	}
	check("B", revB)
}

func TestRemapTriggerConfig(t *testing.T) {
	raw := json.RawMessage(`{"metric_id":"m1","slice":[{"dimension_id":"d1","code":"UK"}],"comparison":">","threshold":5,"workflow_def_id":"w1"}`)
	out, changed := RemapTriggerConfig(raw, map[string]string{"m1": "m2"}, map[string]string{"d1": "d2"}, map[string]string{"w1": "w2"})
	if !changed {
		t.Fatal("nothing moved")
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	slice := got["slice"].([]any)[0].(map[string]any)
	if got["metric_id"] != "m2" || slice["dimension_id"] != "d2" || slice["code"] != "UK" || got["workflow_def_id"] != "w2" || got["threshold"] != float64(5) {
		t.Fatalf("remapped: %s", out)
	}
	if _, changed := RemapTriggerConfig(json.RawMessage(`{"events":["submitted"]}`), nil, nil, nil); changed {
		t.Fatal("a config with no ids changed")
	}
}
