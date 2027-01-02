package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The Optimisation widget (D23 of docs/ADVISOR_FORECASTING_PLAN.md) on the
// sales demo: the developer's definition, set in the widget over its grid,
// checked when the widget is saved and refused when it names what the grid
// does not hold; a business user who may open the dashboard runs it as
// themselves, narrowing the slice and changing a limit's number where the
// widget allows and nothing else; the engine's read answers every cell to
// decide, blank ones included; the plan previewed and saved into its own
// cells as that person, audited; nobody else sees the run; a plan with no
// solution not saved; and the widget carried into a new revision pointed at
// its own objects.
// Requirements: PLN-01, PLN-03
func TestOptimisationWidget(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	catalogue := map[string]any{"engine": map[string]any{"version": "test"}, "methods": []any{}, "reconciliation": []any{},
		"optimisation": []map[string]any{{"id": "highs", "name": "HiGHS", "category": "optimisation", "version": "highspy==test+adapter.1"},
			{"id": "cp_sat", "name": "CP-SAT", "category": "optimisation", "version": "ortools==test+adapter.1", "needs_upper_bound": true}}}
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": catalogue}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	def := func(change func(map[string]any)) map[string]any {
		m := map[string]any{
			"filters":   map[string][]string{d.geoDim: {"EMEA"}, d.periodDim: {"Q3", "Q4"}},
			"decision":  map[string]any{"metric_id": d.metric["target"], "lower": map[string]any{"value": 0}, "upper": map[string]any{"value": 100}},
			"objective": map[string]any{"sense": "maximise", "coefficient": map[string]any{"metric_id": d.metric["revenue"]}},
			"limits": []map[string]any{{"label": "Per quarter", "group_by": []string{d.periodDim}, "op": "<=",
				"bound": map[string]any{"value": 150}}},
			"solver": "highs", "time_limit_seconds": 10, "blank": "zero",
		}
		if change != nil {
			change(m)
		}
		return m
	}
	props := func(dm map[string]any, filterDims ...string) map[string]any {
		return map[string]any{"optimisation": map[string]any{"definition": dm, "filter_dimension_ids": filterDims, "allow_limit_values": true}}
	}
	dashID := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Plan", "revision_id": d.revID}))
	path := "/api/developer/dashboards/" + dashID + "/widgets"
	widget := func(persona string, p map[string]any) (int, map[string]any) {
		return d.widgetReq("POST", path, persona, map[string]any{"widget_type": "optimisation", "ref_id": d.gridID, "widget_props": p,
			"pos_x": 0, "pos_y": 0, "size_w": 800, "size_h": 500})
	}

	// Refused when the widget is saved: each names what is wrong.
	for name, bad := range map[string]map[string]any{
		"calculated decisions": props(def(func(m map[string]any) {
			m["decision"].(map[string]any)["metric_id"] = d.metric["margin"]
		})),
		"a group the grid lacks": props(def(func(m map[string]any) {
			m["limits"].([]map[string]any)[0]["group_by"] = []string{"00000000-0000-0000-0000-00000000dead"}
		})),
		"an unknown field":  props(def(func(m map[string]any) { m["gap"] = 0.1 })),
		"an unknown solver": props(def(func(m map[string]any) { m["solver"] = "gurobi" })),
		"CP-SAT without an upper bound": props(def(func(m map[string]any) {
			m["solver"] = "cp_sat"
			delete(m["decision"].(map[string]any), "upper")
		})),
		"a value and a metric at once": props(def(func(m map[string]any) {
			m["decision"].(map[string]any)["lower"] = map[string]any{"value": 0, "metric_id": d.metric["units"]}
		})),
		"a member that does not exist": props(def(func(m map[string]any) {
			m["filters"] = map[string][]string{d.geoDim: {"MARS"}}
		})),
		"another grid":              props(def(func(m map[string]any) { m["grid_id"] = "00000000-0000-0000-0000-00000000dead" })),
		"narrowing time":            props(def(nil), d.periodDim),
		"an unknown widget setting": {"optimisation": map[string]any{"definition": def(nil), "budget": 1}},
	} {
		if status, out := widget(d.dev, bad); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, status, out)
		}
	}
	if status, _ := widget(d.westRep, props(def(nil), d.geoDim)); status != http.StatusForbidden {
		t.Errorf("a business user sets up an optimisation: %d, want 403", status)
	}
	status, created := widget(d.dev, props(def(nil), d.geoDim))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("widget: %d %v", status, created)
	}
	widgetID := idOf(created)
	base := "/api/dashboard-widgets/" + widgetID + "/optimisation"

	// Wes plans EMEA and reads the Americas.
	d.setAccessRules(d.westRepID, member(d.geo["US"], "read"), member(d.geo["CA"], "read"))
	status, setup := d.widgetReq("GET", base, d.westRep, nil)
	if status != http.StatusOK || setup["configured"] != true || setup["solver"] != "highs" {
		t.Fatalf("setup as Wes: %d %v", status, setup)
	}
	if dec := setup["decision"].(map[string]any); dec["metric_id"] != d.metric["target"] || dec["label"] == "" {
		t.Errorf("the decisions: %v", dec)
	} else if vf, _ := dec["value_format"].(map[string]any); vf == nil || vf["format"] == nil {
		t.Errorf("the decision's format: %v", dec)
	}
	limits := setup["limits"].([]any)
	if len(limits) != 1 || limits[0].(map[string]any)["adjustable"] != true {
		t.Errorf("the limits: %v", limits)
	}
	filters := setup["filters"].([]any)
	if len(filters) != 1 || filters[0].(map[string]any)["dimension_id"] != d.geoDim {
		t.Errorf("the filters offered: %v", filters)
	}
	if fixed := setup["fixed_filters"].([]any); len(fixed) != 1 || fixed[0].(map[string]any)["dimension_id"] != d.periodDim {
		t.Errorf("the fixed slice: %v", fixed)
	}

	// What Wes may not change.
	for name, body := range map[string]map[string]any{
		"a filter on time":   {"filters": map[string][]string{d.periodDim: {"Q1"}}},
		"a limit not there":  {"limit_values": map[string]float64{"3": 10}},
		"an unknown setting": {"solver": "cp_sat"},
	} {
		if status, out := d.widgetReq("POST", base+"/runs", d.westRep, body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, status, out)
		}
	}

	// A run as Wes, of the UK and Germany, with 120 a quarter.
	status, run := d.widgetReq("POST", base+"/runs", d.westRep, map[string]any{
		"filters": map[string][]string{d.geoDim: {"UK", "DE"}}, "limit_values": map[string]float64{"0": 120}})
	if status != http.StatusCreated || run["kind"] != "optimise" || run["source_widget_id"] != widgetID || run["trigger_type"] != "widget" {
		t.Fatalf("run: %d %v", status, run)
	}
	runID := idOf(run)
	if status, _ := d.widgetReq("GET", base+"/runs/"+runID, d.eastRep, nil); status != http.StatusNotFound {
		t.Errorf("Eastin reads Wes's run: %d, want 404", status)
	}
	if _, list := d.widgetReq("GET", base+"/runs", d.westRep, nil); len(list["runs"].([]any)) != 1 {
		t.Errorf("Wes's runs: %v", list)
	}
	jobID, grant := d.claim("fc-1")
	if jobID != runID {
		t.Fatalf("claimed %s, want %s", jobID, runID)
	}
	stored, _ := servicesStoreGet(d, jobID)
	var in struct {
		Kind    string              `json:"kind"`
		GridID  string              `json:"grid_id"`
		Filters map[string][]string `json:"filters"`
		Limits  []struct {
			Bound struct {
				Value float64 `json:"value"`
			} `json:"bound"`
		} `json:"limits"`
	}
	_ = json.Unmarshal(stored, &in)
	if in.Kind != "optimise" || in.GridID != d.gridID || strings.Join(in.Filters[d.geoDim], ",") != "UK,DE" ||
		len(in.Filters[d.periodDim]) != 2 || len(in.Limits) != 1 || in.Limits[0].Bound.Value != 120 {
		t.Fatalf("the engine's input: %s", stored)
	}

	// The engine's read answers every cell to decide (UK and DE × every
	// product × Q3 and Q4), blank ones too.
	status, read, _ := d.read(jobID, grant, map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["target"], d.metric["revenue"]},
		"empty_for": []string{d.metric["target"]}, "filters": map[string][]string{d.geoDim: {"UK", "DE"}, d.periodDim: {"Q3", "Q4"}}})
	if status != http.StatusOK {
		t.Fatalf("read: %d", status)
	}
	var targets []map[string]string
	for _, s := range read.Series {
		if s.Metric == d.metric["target"] {
			if len(s.Values) != 2 {
				t.Fatalf("a target series has %d values, want Q3 and Q4", len(s.Values))
			}
			targets = append(targets, s.Key)
		}
	}
	products := 4 // LAPTOP, MONITOR, LICENSE, SUPPORT (internal/salesdemo)
	if len(targets) != 2*products {
		t.Fatalf("the read answered %d target series, want UK and DE × %d products", len(targets), products)
	}
	cells := []map[string]any{}
	for _, k := range targets {
		for _, q := range []string{"Q3", "Q4"} {
			cells = append(cells, map[string]any{"key": k, "period": q, "before": nil, "after": 15})
		}
	}
	result := map[string]any{"kind": "optimise", "status": "optimal", "status_text": "The best plan there is.",
		"decisions": map[string]any{"metric_id": d.metric["target"], "cells": cells}, "objective": map[string]any{"value": 1234.5},
		"solver": map[string]any{"id": "highs", "version": "highspy==test+adapter.1"}, "time": map[string]any{"dimension_id": d.periodDim},
		"provenance": map[string]any{"read_etag": read.ETag, "engine_version": "test"}}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": result}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	if status, _ := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.eastRep, map[string]any{}); status != http.StatusNotFound {
		t.Errorf("Eastin saves Wes's plan: %d, want 404", status)
	}
	status, preview := d.widgetReq("POST", base+"/runs/"+runID+"/preview", d.westRep, map[string]any{})
	if status != http.StatusOK || preview["cells"] != float64(len(cells)) || preview["can_save"] != true || preview["data_changed"] != false {
		t.Fatalf("preview: %d %v", status, preview)
	}
	status, saved := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{})
	if status != http.StatusOK || saved["cells"] != float64(len(cells)) {
		t.Fatalf("save: %d %v", status, saved)
	}
	var n int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.fact_input WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND value = 15`,
		d.revID, d.metric["target"]).Scan(&n); err != nil || n != len(cells) {
		t.Errorf("the target cells Wes saved: %d (%v), want %d", n, err, len(cells))
	}
	var via, plan, wid, by string
	if err := d.pool.QueryRow(ctx, `SELECT metadata->>'via', metadata->>'plan_status', metadata->>'widget', COALESCE(actor_user_id::text, '') FROM audit.audit_event
		WHERE metadata->>'optimisation_job' = $1 ORDER BY occurred_at DESC LIMIT 1`, jobID).Scan(&via, &plan, &wid, &by); err != nil ||
		via != "optimisation_widget" || plan != "optimal" || wid != widgetID || by != d.westRepID {
		t.Errorf("the save's audit event: via %q status %q widget %q by %q (%v)", via, plan, wid, by, err)
	}

	// The plan in the model now: what was saved, cell by cell.
	if status, plan := d.widgetReq("GET", base+"/runs/"+runID+"/plan", d.westRep, nil); status != http.StatusOK {
		t.Errorf("the plan now: %d %v", status, plan)
	} else {
		vals := plan["values"].([]any)
		held := 0
		for _, v := range vals {
			if v.(map[string]any)["value"] == float64(15) {
				held++
			}
		}
		if len(vals) != len(cells) || held != len(cells) {
			t.Errorf("the plan now holds 15 in %d of %d cells (%d answered)", held, len(cells), len(vals))
		}
	}

	// Another Optimisation widget on the dashboard is another optimisation:
	// it neither lists, shows nor saves the first one's run.
	status, other := widget(d.dev, props(def(func(m map[string]any) { m["solver"] = "cp_sat" })))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("second widget: %d %v", status, other)
	}
	otherBase := "/api/dashboard-widgets/" + idOf(other) + "/optimisation"
	if _, list := d.widgetReq("GET", otherBase+"/runs", d.westRep, nil); len(list["runs"].([]any)) != 0 {
		t.Errorf("the second widget lists the first one's runs: %v", list["runs"])
	}
	for _, p := range []string{"", "/preview", "/save"} {
		method := "POST"
		if p == "" {
			method = "GET"
		}
		if status, _ := d.widgetReq(method, otherBase+"/runs/"+runID+p, d.westRep, map[string]any{}); status != http.StatusNotFound {
			t.Errorf("the first widget's run through the second's route %q: %d, want 404", p, status)
		}
	}

	// A run with no plan: nothing to save.
	if status, out := d.widgetReq("POST", base+"/runs", d.westRep, map[string]any{}); status != http.StatusCreated {
		t.Fatalf("second run: %d %v", status, out)
	}
	jobID, grant = d.claim("fc-1")
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded",
		"result": map[string]any{"kind": "optimise", "status": "infeasible", "status_text": "No plan meets every limit and bound."}}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	if status, out := d.widgetReq("POST", base+"/runs/"+jobID+"/save", d.westRep, map[string]any{}); status != http.StatusConflict ||
		!strings.Contains(out["error"].(string), "No plan meets every limit") {
		t.Errorf("saving an infeasible run: %d %v, want 409 with its status", status, out)
	}

	// A new revision carries the widget, pointed at its own objects.
	newRev := idOf(d.call("POST", "/api/developer/revisions", d.dev, map[string]any{"name": "Copy", "source_revision_id": d.revID, "model_id": d.modelID}))
	var refID string
	var raw []byte
	if err := d.pool.QueryRow(ctx, `SELECT w.ref_id, w.widget_props FROM model.dashboard_widget w JOIN model.dashboard_def b ON b.id = w.dashboard_id
		WHERE b.revision_id = $1::uuid AND w.widget_type = 'optimisation'`, newRev).Scan(&refID, &raw); err != nil {
		t.Fatalf("the new revision's widget: %v", err)
	}
	var cp struct {
		Optimisation struct {
			FilterDimensionIDs []string `json:"filter_dimension_ids"`
			Definition         struct {
				Filters  map[string][]string `json:"filters"`
				Decision struct {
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
			} `json:"definition"`
		} `json:"optimisation"`
	}
	_ = json.Unmarshal(raw, &cp)
	owns := func(table, id string) bool {
		var ok bool
		_ = d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.`+table+` WHERE id = $1::uuid AND revision_id = $2::uuid)`, id, newRev).Scan(&ok)
		return ok
	}
	o := cp.Optimisation
	ok := owns("grid_def", refID) && owns("metric_def", o.Definition.Decision.MetricID) && owns("metric_def", o.Definition.Objective.Coefficient.MetricID) &&
		len(o.Definition.Limits) == 1 && owns("dimension_def", o.Definition.Limits[0].GroupBy[0]) &&
		len(o.FilterDimensionIDs) == 1 && owns("dimension_def", o.FilterDimensionIDs[0]) && len(o.Definition.Filters) == 2
	for dim := range o.Definition.Filters {
		ok = ok && owns("dimension_def", dim)
	}
	if !ok {
		t.Errorf("the copy names another revision's objects: grid %s, %s", refID, raw)
	}
}

// servicesStoreGet is a job's stored input.
func servicesStoreGet(d *serviceDemo, jobID string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := d.pool.QueryRow(context.Background(), `SELECT input FROM service.job WHERE id = $1::uuid`, jobID).Scan(&raw)
	return raw, err
}
