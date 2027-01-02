package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
)

// The owner's review of 2026-12-29 (docs/ADVISOR_FORECASTING_PLAN.md, D20 and
// D22) on the Forecast widget: accuracy figures saved into an existing input
// metric with the forecast, in the same save; values dragged on the chart
// saved in place of the forecast's, only where the developer allows it and
// only into the save's own cells; settings that name what cannot be refused.
// Requirements: AUT-03, MAN-02, QAL-01
func TestForecastWidgetAdjustAndAccuracy(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": testCatalogue}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	dashID := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Forecast", "revision_id": d.revID}))
	cfg := func(change func(map[string]any)) map[string]any {
		c := map[string]any{
			"metric_ids": []string{d.metric["units"]}, "filter_dimension_ids": []string{d.geoDim},
			"default_filters": map[string][]string{d.geoDim: {"UK"}},
			"horizon":         2, "max_horizon": 4, "method_ids": []string{"seasonal_naive", "auto_ets"}, "auto_selection": true,
			"levels":       []int{80},
			"destinations": []any{map[string]any{"label": "Target", "source_metric_id": d.metric["units"], "metric_id": d.metric["target"]}},
			"allow_adjust": true,
			"accuracy":     []any{map[string]any{"kpi": "mape", "source_metric_id": d.metric["units"], "metric_id": d.metric["revenue"]}},
		}
		if change != nil {
			change(c)
		}
		return map[string]any{"forecast": c}
	}
	path := "/api/developer/dashboards/" + dashID + "/widgets"
	widget := func(props map[string]any) (int, map[string]any) {
		return d.widgetReq("POST", path, d.dev, map[string]any{"widget_type": "forecast", "ref_id": d.gridID, "widget_props": props,
			"pos_x": 0, "pos_y": 0, "size_w": 800, "size_h": 500})
	}
	for name, bad := range map[string]func(map[string]any){
		"an unknown figure": func(c map[string]any) {
			c["accuracy"] = []any{map[string]any{"kpi": "r2", "source_metric_id": d.metric["units"], "metric_id": d.metric["revenue"]}}
		},
		"a figure into a calculated metric": func(c map[string]any) {
			c["accuracy"] = []any{map[string]any{"kpi": "mape", "source_metric_id": d.metric["units"], "metric_id": d.metric["margin"]}}
		},
		"an unknown history_to": func(c map[string]any) { c["history_to"] = "yesterday" },
	} {
		if status, out := widget(cfg(bad)); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, status, out)
		}
	}
	status, out := widget(cfg(nil))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("widget: %d %v", status, out)
	}
	widgetID := idOf(out)
	base := "/api/dashboard-widgets/" + widgetID + "/forecast"
	setup := d.call("GET", base, d.westRep, nil)
	if setup["allow_adjust"] != true || setup["accuracy"].(map[string]any)[d.metric["units"]] != 1.0 {
		t.Fatalf("the setup: allow_adjust %v, accuracy %v", setup["allow_adjust"], setup["accuracy"])
	}

	run := d.call("POST", base+"/runs", d.westRep, map[string]any{"metric_id": d.metric["units"], "horizon": 2})
	runID := idOf(run)
	jobID, grant := d.claim("fc-1")
	if jobID != runID {
		t.Fatalf("claimed %s, want %s", jobID, runID)
	}
	_, read, _ := d.read(jobID, grant, map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"]},
		"filters": map[string][]string{d.geoDim: {"UK"}}})
	series := []any{}
	var firstKey map[string]string
	for i, s := range read.Series {
		if i == 0 {
			firstKey = s.Key
		}
		series = append(series, map[string]any{"key": s.Key, "selected": "auto_ets",
			"forecasts": map[string]any{"auto_ets": map[string]any{"mean": []float64{10, 20}}, "seasonal_naive": map[string]any{"mean": []float64{11, 21}}},
			"scores":    map[string]any{"auto_ets": map[string]any{"mape": 0.125, "wape": 0.1}, "seasonal_naive": map[string]any{"mape": 0.2}}})
	}
	if len(series) == 0 {
		t.Fatal("the run read no series")
	}
	result := map[string]any{"kind": "forecast",
		"time":       map[string]any{"dimension_id": d.periodDim, "cutoff": "Q2", "periods": []map[string]string{{"code": "Q3"}, {"code": "Q4"}}},
		"series":     series,
		"methods":    []map[string]string{{"id": "auto_ets", "version": "test"}, {"id": "seasonal_naive", "version": "test"}},
		"provenance": map[string]any{"read_etag": read.ETag, "engine_version": "test"}}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": result}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}

	adjust := []map[string]any{{"key": firstKey, "period": "Q4", "value": 999}}
	preview := d.call("POST", base+"/runs/"+runID+"/preview", d.westRep, map[string]any{"destination": 0, "adjustments": adjust})
	if preview["cells"] != float64(2*len(series)) || preview["accuracy_values"] != float64(len(series)) || preview["adjusted_by_hand"] != 1.0 {
		t.Fatalf("preview: cells %v, accuracy %v, adjusted %v", preview["cells"], preview["accuracy_values"], preview["adjusted_by_hand"])
	}
	if status, out := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{"destination": 0,
		"adjustments": []map[string]any{{"key": map[string]string{d.geoDim: "MARS"}, "period": "Q4", "value": 1}}}); status != http.StatusBadRequest {
		t.Errorf("an adjustment of a cell the forecast does not save: %d %v, want 400", status, out)
	}
	d.call("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{"destination": 0, "adjustments": adjust})
	cell := func(metric, period string) float64 {
		var v float64
		if err := d.pool.QueryRow(ctx, `
			SELECT value FROM runtime.fact_input WHERE revision_id = $1::uuid AND metric_id = $2::uuid
			  AND dim_members->>$3 = $4 AND dim_members->>$5 = $6 AND dim_members->>$7 = $8 ORDER BY entered_at DESC LIMIT 1`,
			d.revID, d.metric[metric], d.geoDim, firstKey[d.geoDim], d.prodDim, firstKey[d.prodDim], d.periodDim, period).Scan(&v); err != nil {
			t.Fatalf("%s at %s: %v", metric, period, err)
		}
		return v
	}
	if v := cell("target", "Q4"); v != 999 {
		t.Errorf("the dragged value: %v, want 999", v)
	}
	if v := cell("target", "Q3"); v != 10 {
		t.Errorf("a value not dragged: %v, want the forecast's 10", v)
	}
	if v := cell("revenue", "Q2"); v != 0.125 {
		t.Errorf("the MAPE saved at the data cutoff: %v, want 0.125", v)
	}
	var hand, figures string
	if err := d.pool.QueryRow(ctx, `SELECT metadata->>'adjusted_by_hand', metadata->>'accuracy_values' FROM audit.audit_event
		WHERE metadata->>'forecast_job' = $1 ORDER BY occurred_at DESC LIMIT 1`, runID).Scan(&hand, &figures); err != nil || hand != "1" {
		t.Errorf("the save's audit event: adjusted %q, figures %q (%v)", hand, figures, err)
	}

	// Without the developer's leave, nothing is dragged.
	if status, out := d.widgetReq("PATCH", "/api/developer/dashboards/"+dashID+"/widgets/"+widgetID, d.dev, map[string]any{
		"widget_props": cfg(func(c map[string]any) { c["allow_adjust"] = false })}); status != http.StatusOK {
		t.Fatalf("patch: %d %v", status, out)
	}
	if status, out := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{"destination": 0, "adjustments": adjust}); status != http.StatusBadRequest ||
		!strings.Contains(out["error"].(string), "adjusted") {
		t.Errorf("an adjustment the widget does not allow: %d %v, want 400", status, out)
	}
}

// "Learn up to the previous period" (D21): the period before the one a run
// falls in, by the periods' start dates; refused when they have none.
func TestPreviousPeriod(t *testing.T) {
	start := func(s string) *string { return &s }
	desc := services.GridDesc{Dimensions: []services.DescDim{{ID: "t", DimensionType: "time", Members: []services.DescMember{
		{Code: "FY"}, {Code: "2026-11", ParentCode: "FY", PeriodStart: start("2026-11-01")},
		{Code: "2026-12", ParentCode: "FY", PeriodStart: start("2026-12-01")}, {Code: "2027-01", ParentCode: "FY", PeriodStart: start("2027-01-01")},
	}}}}
	for now, want := range map[string]string{"2026-12-29": "2026-11", "2027-01-07": "2026-12", "2027-03-01": "2027-01"} {
		at, _ := time.Parse("2006-01-02", now)
		if got, err := previousPeriod(desc, "t", at); err != nil || got != want {
			t.Errorf("on %s: %q (%v), want %q", now, got, err, want)
		}
	}
	if _, err := previousPeriod(desc, "t", time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Error("no period before the first was found one")
	}
	desc.Dimensions[0].Members = []services.DescMember{{Code: "Q1"}, {Code: "Q2"}}
	if _, err := previousPeriod(desc, "t", time.Now()); err == nil || !strings.Contains(err.Error(), "start dates") {
		t.Errorf("periods without dates: %v", err)
	}
}
