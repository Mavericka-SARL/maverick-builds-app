package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// An input recorded only where something happened (a promotion flag) can
// say that its empty cell means none (migration 227, found
// 2026-12-31): grid reads give such cells as 0, not absent, while a member
// hidden from the reader stays hidden; a calculated metric holds no such
// setting; a new revision keeps it; and forecasting counts the feature's
// blanks as 0 whatever asked for the forecast.
//
// Requirements: FCT-01, CTX-04
func TestBlankAsZero(t *testing.T) {
	f := setupConnector(t)
	f.setAccessRules(f.roID, member(f.geo["AMER"], "hidden"))
	reed := f.as(f.ro)
	units := f.metric["units"]
	byCountryAndProduct := func() map[string]map[string]any {
		res := reed.must("query_grid", f.ctxArgs(map[string]any{"grid_id": f.gridID, "metric_ids": []string{units},
			"filters": map[string]string{f.periodDim: "Q1"}, "group_by": f.geoDim, "then_by": []string{f.prodDim}, "leaves_only": true}))
		out := map[string]map[string]any{}
		for _, r := range res["rows"].([]any) {
			row := r.(map[string]any)
			out[row["member_code"].(string)+"/"+row["member_code_2"].(string)] = row[units].(map[string]any)
		}
		return out
	}

	before := byCountryAndProduct()
	if got, _ := valueOf(t, before["UK/LAPTOP"]); got != 900 {
		t.Fatalf("UK laptops in Q1: %v", before["UK/LAPTOP"])
	}
	if before["DE/MONITOR"]["state"] == "ok" {
		t.Fatalf("an empty cell reads as a value before the setting: %v", before["DE/MONITOR"])
	}

	// The developer says an empty units cell means none.
	f.call("PATCH", "/api/developer/metrics/"+units, f.dev, map[string]any{"blank_as_zero": true})

	after := byCountryAndProduct()
	for key, v := range after {
		if strings.HasPrefix(key, "US/") || strings.HasPrefix(key, "CA/") {
			t.Errorf("a hidden country is read: %s %v", key, v)
		}
		if v["state"] != "ok" {
			t.Errorf("%s: %v, want a value", key, v)
		}
	}
	if got, _ := valueOf(t, after["DE/MONITOR"]); got != 0 {
		t.Errorf("Germany's monitors in Q1: %v, want 0", after["DE/MONITOR"])
	}
	if got, _ := valueOf(t, after["UK/LAPTOP"]); got != 900 {
		t.Errorf("a recorded value changed: %v", after["UK/LAPTOP"])
	}
	// One total of an empty slice is 0 too, and the read says why.
	total := reed.must("query_grid", f.ctxArgs(map[string]any{"grid_id": f.gridID, "metric_ids": []string{units},
		"filters": map[string]string{f.geoDim: "DE", f.prodDim: "MONITOR", f.periodDim: "Q1"}}))
	if got, state := valueOf(t, total["rows"].([]any)[0].(map[string]any)["value"]); state != "ok" || got != 0 {
		t.Errorf("an empty slice's total: %v (%s), want 0", got, state)
	}
	if notes := fmt.Sprint(total["notes"]); !strings.Contains(notes, "an empty cell means none") {
		t.Errorf("the read does not say a blank counts as 0: %s", notes)
	}
	desc := reed.must("describe_source", f.ctxArgs(map[string]any{"source_id": f.gridID}))
	var described bool
	for _, m := range desc["metrics"].([]any) {
		if mm := m.(map[string]any); mm["id"] == units {
			described = mm["blank_as_zero"] == true
		}
	}
	if !described {
		t.Errorf("describe_source does not say units' blank counts as 0")
	}

	// A calculated metric's value is its formula's: it holds no such setting.
	margin := f.metric["margin"]
	f.call("PATCH", "/api/developer/metrics/"+margin, f.dev, map[string]any{"blank_as_zero": true})
	var marginSet, unitsSet bool
	if err := f.pool.QueryRow(context.Background(), `SELECT
		(SELECT blank_as_zero FROM model.metric_def WHERE id = $1::uuid),
		(SELECT blank_as_zero FROM model.metric_def WHERE id = $2::uuid)`, margin, units).Scan(&marginSet, &unitsSet); err != nil || marginSet || !unitsSet {
		t.Errorf("stored: margin %v, units %v (%v); want false and true", marginSet, unitsSet, err)
	}

	// A new revision keeps it.
	rev := f.call("POST", "/api/developer/revisions", f.dev, map[string]any{"model_id": f.modelID, "name": "Next", "source_revision_id": f.revID})
	var copied bool
	if err := f.pool.QueryRow(context.Background(), `SELECT blank_as_zero FROM model.metric_def
		WHERE revision_id = $1::uuid AND name = 'units'`, rev["id"]).Scan(&copied); err != nil || !copied {
		t.Errorf("the new revision's units: blank_as_zero %v (%v)", copied, err)
	}

	// Forecasting counts its blanks as 0 whatever asked for the forecast.
	svc := NewServices(ServicesConfig{})
	_ = NewHandlerWithDeps(logger.New("test"), f.pool, nil, Deps{Services: svc})
	in := &services.ForecastInput{Features: []services.ForecastFeature{{MetricID: units}, {MetricID: f.metric["revenue"]}}}
	if err := svc.h.applyMetricBlankRules(context.Background(), f.modelID, in); err != nil {
		t.Fatal(err)
	}
	if in.Features[0].Blank != "zero" || in.Features[1].Blank != "" {
		t.Errorf("features: %+v; want units zero, revenue as asked", in.Features)
	}
	if code, _ := f.req("PATCH", "/api/developer/metrics/"+units, f.dev, map[string]any{"blank_as_zero": false}); code != http.StatusOK {
		t.Errorf("turning it off: %d", code)
	}
}
