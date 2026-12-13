package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/query"
)

// TestChartReadsStoredRowsUnlessRecalcPending: a dashboard chart reads a
// calculated metric's value at a point from the row the scheduler persisted
// there (a sum's one-period slice, a formula's) instead of working it out
// again from every leaf under it — and, while the revision's recalculation is
// pending, works it out from the inputs as before, so a write shows at once.
// The persisted row is changed by hand to tell the two apart.
func TestChartReadsStoredRowsUnlessRecalcPending(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	ctx := context.Background()
	q1 := map[string]string{d.periodDim: "Q1"}
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, okSum := d.calcValue("margin", q1)
		_, okPct := d.calcValue("margin_pct", q1)
		if okSum && okPct && !d.recalcPendingNow(ctx) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Q1 slice rows of margin and margin_pct never landed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	storedSum, _ := d.calcValue("margin", q1)
	storedPct, _ := d.calcValue("margin_pct", q1)

	dash := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Board", "revision_id": d.revID}))
	chart := idOf(d.call("POST", "/api/developer/dashboards/"+dash+"/widgets", d.dev, map[string]any{
		"widget_type": "chart", "ref_id": d.gridID, "widget_props": map[string]any{"chart": map[string]any{
			"chart_type": "bar", "dimension_id": d.periodDim, "metric_ids": []string{d.metric["margin"], d.metric["margin_pct"]},
			"hide_rollup_members": true}}}))
	q1Values := func() (float64, float64) {
		t.Helper()
		status, raw := d.req("POST", "/api/dashboard-widgets/"+chart+"/chart-data", d.dev, map[string]any{"context": map[string]string{}})
		if status != 200 {
			t.Fatalf("chart data: %d %s", status, raw)
		}
		var data struct {
			Categories []struct{ Key string } `json:"categories"`
			Series     []struct {
				MetricID string     `json:"metric_id"`
				Values   []*float64 `json:"values"`
			} `json:"series"`
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("chart data: %v", err)
		}
		at := map[string]float64{}
		for i, c := range data.Categories {
			if c.Key != "Q1" {
				continue
			}
			for _, s := range data.Series {
				if i < len(s.Values) && s.Values[i] != nil {
					at[s.MetricID] = *s.Values[i]
				}
			}
		}
		return at[d.metric["margin"]], at[d.metric["margin_pct"]]
	}

	if sum, pct := q1Values(); !nearly(sum, storedSum) || !nearly(pct, storedPct) {
		t.Fatalf("Q1 margin %v, margin_pct %v; the persisted rows say %v, %v", sum, pct, storedSum, storedPct)
	}
	// A persisted row that differs from its formula's value: the chart shows
	// the row, as the grid and the KPI tiles do.
	for _, m := range []string{"margin", "margin_pct"} {
		raw, _ := json.Marshal(q1)
		if _, err := d.pool.Exec(ctx, `UPDATE runtime.calc_result SET value = value + 1000
			WHERE model_id=$1::uuid AND revision_id=$2::uuid AND metric_id=$3::uuid AND dim_members=$4::jsonb`,
			d.modelID, d.revID, d.metric[m], string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if sum, pct := q1Values(); !nearly(sum, storedSum+1000) || !nearly(pct, storedPct+1000) {
		t.Errorf("with the rows changed: Q1 margin %v, margin_pct %v, want the rows' %v, %v", sum, pct, storedSum+1000, storedPct+1000)
	}
	// A second row at the point (2026-11-30: the stored rows are read plainly,
	// a pass leaving one per cell): an older one never shows, a newer one does
	// — what the latest-per-cell query answered.
	second := func(delta float64, at string) {
		t.Helper()
		raw, _ := json.Marshal(q1)
		for m, v := range map[string]float64{"margin": storedSum + delta, "margin_pct": storedPct + delta} {
			if _, err := d.pool.Exec(ctx, `INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value, calc_at)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::jsonb, $5, now() + $6::interval)`,
				d.modelID, d.revID, d.metric[m], string(raw), v, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	second(-5000, "-1 hour")
	if sum, pct := q1Values(); !nearly(sum, storedSum+1000) || !nearly(pct, storedPct+1000) {
		t.Errorf("with an older second row: Q1 margin %v, margin_pct %v, want the latest rows' %v, %v", sum, pct, storedSum+1000, storedPct+1000)
	}
	second(2000, "1 hour")
	if sum, pct := q1Values(); !nearly(sum, storedSum+2000) || !nearly(pct, storedPct+2000) {
		t.Errorf("with a newer second row: Q1 margin %v, margin_pct %v, want the latest rows' %v, %v", sum, pct, storedSum+2000, storedPct+2000)
	}
	// A recalculation pending: the rows may be behind a write, so every point
	// is worked out from the inputs.
	if _, err := d.pool.Exec(ctx, `
		INSERT INTO runtime.revision_recalc_state (revision_id, requested, done, updated_at) VALUES ($1::uuid, 1, 0, now())
		ON CONFLICT (revision_id) DO UPDATE SET requested = runtime.revision_recalc_state.done + 1, updated_at = now()`, d.revID); err != nil {
		t.Fatal(err)
	}
	if sum, pct := q1Values(); !nearly(sum, storedSum) || !nearly(pct, storedPct) {
		t.Errorf("recalculation pending: Q1 margin %v, margin_pct %v, want them worked out: %v, %v", sum, pct, storedSum, storedPct)
	}
}

// recalcPendingNow is the gateway's recalcPending, read directly.
func (d *salesDemo) recalcPendingNow(ctx context.Context) bool {
	var pending bool
	_ = d.pool.QueryRow(ctx, `SELECT requested > done FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, d.revID).Scan(&pending)
	return pending
}

// TestGridOwnDescription: a dashboard widget's description comes in two
// parts it merges — fields=grid with meta_only, the grid's own dimensions
// and metrics without the model's (all_dimensions and all_metrics empty),
// and fields=model with meta_only and no grid, the model's once (dimensions
// and metrics, which would repeat them, empty). The model's part equals what
// the grid's whole description carries, for a viewer with a hidden member
// too, so the merge is what one read gave.
func TestGridOwnDescription(t *testing.T) {
	d := setupSalesDemo(t)
	d.setAccessRules(d.roID, member(d.geo["AMER"], "hidden"))
	type description struct {
		Dimensions    []json.RawMessage `json:"dimensions"`
		Metrics       []json.RawMessage `json:"metrics"`
		AllDimensions []json.RawMessage `json:"all_dimensions"`
		AllMetrics    []json.RawMessage `json:"all_metrics"`
	}
	read := func(persona, query string) description {
		t.Helper()
		status, raw := d.req("GET", "/api/grid?revision_id="+d.revID+"&meta_only=1"+query, persona, nil)
		if status != 200 {
			t.Fatalf("description %s as %s: %d %s", query, persona, status, raw)
		}
		var g description
		if err := json.Unmarshal(raw, &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	same := func(a, b []json.RawMessage) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	}
	grid := "&grid_def_id=" + url.QueryEscape(d.gridID)
	for _, persona := range []string{d.dev, d.ro} {
		whole := read(persona, grid)
		if len(whole.Dimensions) == 0 || len(whole.Metrics) == 0 || len(whole.AllDimensions) == 0 || len(whole.AllMetrics) == 0 {
			t.Fatalf("%s, whole description: %d dimensions, %d metrics, %d/%d of the model's", persona,
				len(whole.Dimensions), len(whole.Metrics), len(whole.AllDimensions), len(whole.AllMetrics))
		}
		own := read(persona, grid+"&fields=grid")
		if !same(own.Dimensions, whole.Dimensions) || !same(own.Metrics, whole.Metrics) || len(own.AllDimensions) != 0 || len(own.AllMetrics) != 0 {
			t.Errorf("%s, fields=grid: %d dimensions, %d metrics, %d/%d of the model's; want the grid's own and none of the model's",
				persona, len(own.Dimensions), len(own.Metrics), len(own.AllDimensions), len(own.AllMetrics))
		}
		model := read(persona, "&fields=model")
		if !same(model.AllDimensions, whole.AllDimensions) || !same(model.AllMetrics, whole.AllMetrics) {
			t.Errorf("%s, fields=model: the model's dimensions and metrics differ from the grid's whole description", persona)
		}
		if len(model.Dimensions) != 0 || len(model.Metrics) != 0 {
			t.Errorf("%s, fields=model: %d dimensions and %d metrics repeated", persona, len(model.Dimensions), len(model.Metrics))
		}
		plain := read(persona, "")
		if !same(plain.Dimensions, plain.AllDimensions) || !same(plain.AllDimensions, model.AllDimensions) {
			t.Errorf("%s: the model-wide description without fields changed", persona)
		}
	}
	// Reed's hidden Americas are absent from his model part.
	reed := read(d.ro, "&fields=model")
	raw, _ := json.Marshal(reed.AllDimensions)
	if strings.Contains(string(raw), `"AMER"`) || strings.Contains(string(raw), `"US"`) {
		t.Errorf("Reed's model description names a hidden member")
	}
}

// TestAccessRulesApplyOnTheNextRead: a reader's access rules are kept for
// every read of the model at one data generation (writeguard.RuleMaps) — a
// grid read, which names its generation, and a list of dimensions, which
// takes it from the request (writeguard.WithReadRules); a rule given or taken
// away is a new generation, so the very next read answers by it — a member
// hidden is gone at once, and back once the rule is removed.
func TestAccessRulesApplyOnTheNextRead(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	type withMembers struct {
		Members []struct{ Code string } `json:"members"`
	}
	listed := func(dims []withMembers, code string) bool {
		for _, dim := range dims {
			for _, m := range dim.Members {
				if m.Code == code {
					return true
				}
			}
		}
		return false
	}
	inGrid := func(code string) bool {
		t.Helper()
		status, raw := d.req("GET", "/api/grid?revision_id="+d.revID+"&grid_def_id="+url.QueryEscape(d.gridID), d.ro, nil)
		if status != 200 {
			t.Fatalf("grid: %d %s", status, raw)
		}
		var g struct {
			Dimensions []withMembers `json:"dimensions"`
		}
		if err := json.Unmarshal(raw, &g); err != nil {
			t.Fatal(err)
		}
		return listed(g.Dimensions, code)
	}
	inList := func(code string) bool {
		t.Helper()
		status, raw := d.req("GET", "/api/dimensions?revision_id="+d.revID, d.ro, nil)
		if status != 200 {
			t.Fatalf("dimensions: %d %s", status, raw)
		}
		var dims []withMembers
		if err := json.Unmarshal(raw, &dims); err != nil {
			t.Fatal(err)
		}
		return listed(dims, code)
	}
	for round := 1; round <= 2; round++ {
		// Read twice: the second answer comes from the shared rules.
		for i := 0; i < 2; i++ {
			if !inGrid("US") || !inList("US") {
				t.Fatalf("round %d: US hidden before any rule (grid %v, list %v)", round, inGrid("US"), inList("US"))
			}
		}
		d.setAccessRules(d.roID, member(d.geo["AMER"], "hidden"))
		for i := 0; i < 2; i++ {
			if inList("US") {
				t.Errorf("round %d: US still listed on read %d after the Americas were hidden", round, i+1)
			}
			if inGrid("US") {
				t.Errorf("round %d: US still in the grid on read %d after the Americas were hidden", round, i+1)
			}
		}
		d.setAccessRules(d.roID)
	}
	if !inList("US") || !inGrid("US") {
		t.Errorf("US still hidden on the read after the rule was removed")
	}
}

// TestDashboardNamesChartDimensions: a business dashboard's answer names each
// chart widget's grid dimensions (grid_dimension_ids), so the chart sends
// the page's selector values on them without reading its grid's description
// first; other widgets carry none.
func TestDashboardNamesChartDimensions(t *testing.T) {
	d := setupSalesDemo(t)
	dash := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Dims", "revision_id": d.revID}))
	chart := idOf(d.call("POST", "/api/developer/dashboards/"+dash+"/widgets", d.dev, map[string]any{
		"widget_type": "chart", "ref_id": d.gridID, "widget_props": map[string]any{"chart": map[string]any{
			"chart_type": "bar", "dimension_id": d.periodDim, "metric_ids": []string{d.metric["margin"]}}}}))
	grid := idOf(d.call("POST", "/api/developer/dashboards/"+dash+"/widgets", d.dev, map[string]any{"widget_type": "grid", "ref_id": d.gridID}))
	status, raw := d.req("GET", "/api/dashboards/"+dash, d.ro, nil)
	if status != 200 {
		t.Fatalf("dashboard: %d %s", status, raw)
	}
	var got struct {
		Widgets []struct {
			ID               string   `json:"id"`
			GridDimensionIDs []string `json:"grid_dimension_ids"`
		} `json:"widgets"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := []string{d.geoDim, d.prodDim, d.periodDim}
	slices.Sort(want)
	for _, w := range got.Widgets {
		dims := slices.Sorted(slices.Values(w.GridDimensionIDs))
		switch w.ID {
		case chart:
			if !slices.Equal(dims, want) {
				t.Errorf("chart widget names %v, want the grid's %v", dims, want)
			}
		case grid:
			if len(dims) != 0 {
				t.Errorf("grid widget names %v, want none", dims)
			}
		}
	}
}

// TestChartReadsStoredRowsForAViewerWithAHiddenMember: a viewer with a
// hidden member reads a calculated metric's stored row wherever the row
// reads nothing hidden (EMEA, the Americas hidden), and works out a point
// whose row would include what is hidden. Such a viewer read no stored row
// at all, so every chart point was computed again by a second evaluator
// (2026-12-13).
func TestChartReadsStoredRowsForAViewerWithAHiddenMember(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	ctx := context.Background()
	emeaQ1 := map[string]string{d.geoDim: "EMEA"}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, ok := d.calcValue("margin_pct", emeaQ1); ok && !d.recalcPendingNow(ctx) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the EMEA slice row of margin_pct never landed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stored, _ := d.calcValue("margin_pct", emeaQ1)
	raw, _ := json.Marshal(emeaQ1)
	if _, err := d.pool.Exec(ctx, `UPDATE runtime.calc_result SET value = value + 1000
		WHERE model_id=$1::uuid AND revision_id=$2::uuid AND metric_id=$3::uuid AND dim_members=$4::jsonb`,
		d.modelID, d.revID, d.metric["margin_pct"], string(raw)); err != nil {
		t.Fatal(err)
	}
	d.setAccessRules(d.roID, member(d.geo["AMER"], "hidden"))

	dash := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Board", "revision_id": d.revID}))
	chart := idOf(d.call("POST", "/api/developer/dashboards/"+dash+"/widgets", d.dev, map[string]any{
		"widget_type": "chart", "ref_id": d.gridID, "widget_props": map[string]any{"chart": map[string]any{
			"chart_type": "bar", "dimension_id": d.geoDim, "metric_ids": []string{d.metric["margin_pct"]}}}}))
	status, body := d.req("POST", "/api/dashboard-widgets/"+chart+"/chart-data", d.ro, map[string]any{"context": map[string]string{}})
	if status != 200 {
		t.Fatalf("chart data as the viewer: %d %s", status, body)
	}
	var data struct {
		Categories []struct{ Key string } `json:"categories"`
		Series     []struct {
			Values []*float64 `json:"values"`
		} `json:"series"`
	}
	if err := json.Unmarshal(body, &data); err != nil || len(data.Series) != 1 {
		t.Fatalf("chart data: %v %s", err, body)
	}
	at := map[string]*float64{}
	for i, c := range data.Categories {
		if i < len(data.Series[0].Values) {
			at[c.Key] = data.Series[0].Values[i]
		}
	}
	if v := at["EMEA"]; v == nil || !nearly(*v, stored+1000) {
		got := "no value"
		if v != nil {
			got = fmt.Sprint(*v)
		}
		t.Errorf("EMEA for the viewer = %s, want the stored row %v", got, stored+1000)
	}
	if _, shown := at["AMER"]; shown {
		t.Error("the hidden Americas are charted")
	}
	if v := at["WORLD"]; v != nil && nearly(*v, stored+1000) {
		t.Errorf("WORLD for the viewer = %v: a total over the hidden Americas must be worked out, not read", *v)
	}
}

// TestChartTotalOfNothingStoredIsNoValue: a served metric (one reading
// SUMIFS) whose every cell under a point is blank has no value there for a
// workflow condition and the chat connector (MetricValuesAt), as on the
// grid — not the 0 a sum of nothing is (reported 2026-11-09; checked
// 2026-12-13, it no longer happens). France,
// a region added with no revenue, stores no row of `IF(SUMIFS(revenue,
// geography, geography) > 0, revenue, "")`.
func TestChartTotalOfNothingStoredIsNoValue(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	d.call("POST", "/api/developer/dimensions/"+d.geoDim+"/members", d.dev, map[string]any{"code": "FR", "label": "France"})
	sold := idOf(d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "sold_rev", "is_input": false,
		"formula": `IF(SUMIFS(revenue, geography, geography) > 0, revenue, "")`, "agg_rule": "sum", "revision_id": d.revID}))
	d.call("POST", "/api/developer/grids/"+d.gridID+"/metrics/"+sold, d.dev, nil)
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM runtime.calc_result WHERE metric_id=$1::uuid`, sold).Scan(&n); err == nil && n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sold_rev never landed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// As a workflow condition and the chat connector read it.
	resolver := query.NewChartResolver(d.pool)
	for code, want := range map[string]bool{"FR": false, "UK": true} {
		vals, err := resolver.MetricValuesAt(context.Background(), d.modelID, d.revID, []string{"sold_rev"}, map[string]string{d.geoDim: code})
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		v := vals["sold_rev"]
		if got := !v.IsBlank(); got != want {
			t.Errorf("sold_rev at %s = %v (blank %v); want a value %v", code, v, v.IsBlank(), want)
		}
	}
}
