package gateway

import (
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/query"
)

// A formula reading an input totalled as a rate (list_price: revenue ÷
// units), above that input's leaves, reads its operands' ratio there in the
// scheduler's rows and in the scoped grid read of a viewer with a hidden
// member alike — not the mean of the prices (2026-11-24). sales_value =
// units × list_price is then the revenue at every total.
func TestFormulaReadsAnInputRateAsItsRatioInEveryReader(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	price := idOf(d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "list_price", "is_input": true, "agg_rule": "rate",
		"agg_numerator_metric_id": d.metric["revenue"], "agg_denominator_metric_id": d.metric["units"], "revision_id": d.revID}))
	value := idOf(d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "sales_value", "is_input": false,
		"formula": "={units} * {list_price}", "agg_rule": "formula", "revision_id": d.revID}))
	for _, id := range []string{price, value} {
		d.call("POST", "/api/developer/grids/"+d.gridID+"/metrics/"+id, d.dev, nil)
	}
	for _, c := range []struct {
		geo, prod, period string
		price             float64
	}{{"UK", "LAPTOP", "Q1", 1000}, {"DE", "LAPTOP", "Q1", 5000}, {"US", "LICENSE", "Q1", 2000}, {"CA", "LICENSE", "Q2", 2000}} {
		d.call("POST", "/api/cells", d.dev, map[string]any{"model_id": d.modelID, "metric_id": price, "revision_id": d.revID,
			"dim_codes": map[string]string{d.geoDim: c.geo, d.prodDim: c.prod, d.periodDim: c.period}, "value": c.price})
	}
	total := func() (float64, bool) {
		var v float64
		err := d.pool.QueryRow(t.Context(), `SELECT value FROM runtime.calc_result WHERE metric_id=$1::uuid AND dim_members='{}'::jsonb
			ORDER BY calc_at DESC LIMIT 1`, value).Scan(&v)
		return v, err == nil
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if v, ok := total(); ok && nearly(v, 1_900_000) {
			break
		}
		if time.Now().After(deadline) {
			v, _ := total()
			t.Fatalf("the scheduler's total of sales_value = %v, want the revenue 1,900,000", v)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// As a workflow condition, the chat connector and a chart work it out.
	vals, err := query.NewChartResolver(d.pool).MetricValuesAt(t.Context(), d.modelID, d.revID, []string{"sales_value"}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := vals["sales_value"].Number(); !ok || !nearly(n, 1_900_000) {
		t.Errorf("sales_value worked out at the total = %v, want 1,900,000", vals["sales_value"])
	}

	// A viewer without Canada: the visible revenue, 1,800,000.
	d.setAccessRules(d.roID, member(d.geo["CA"], "hidden"))
	status, raw := d.req("GET", "/api/grid?revision_id="+d.revID+"&grid_def_id="+url.QueryEscape(d.gridID), d.ro, nil)
	if status != 200 {
		t.Fatalf("grid as the viewer: %d %s", status, raw)
	}
	var g struct {
		Totals map[string]float64 `json:"totals"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if v, ok := g.Totals[value]; !ok || !nearly(v, 1_800_000) {
		t.Errorf("sales_value total for a viewer without Canada = %v (present %v), want 1,800,000", v, ok)
	}
}
