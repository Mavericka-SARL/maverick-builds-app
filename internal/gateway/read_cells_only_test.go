package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A grid widget reads its metadata apart (meta_only) and asks its cells read
// for the cells alone (fields=cells), and only the metrics it shows
// (metric_ids): the same values, without the model's dimensions and metrics
// (~950 KB of a ~1 MB answer on a 31-dimension model) and without the
// metrics it does not show (a portfolio grid of 13 shown for one worked out
// 445,200 cells to draw 70, 2026-11-28). Without fields=cells, metric_ids
// changes nothing.
func TestCellsOnlyReadOfTheShownMetrics(t *testing.T) {
	f := setupRestrictedFixture(t)
	f.hide() // no rules: the read is served from stored rows
	raw := func(query, scope string) (map[string]json.RawMessage, gridRead) {
		t.Helper()
		path := "/api/grid?grid_def_id=" + f.plan + query
		if scope != "" {
			path += "&scope=" + url.QueryEscape(scope)
		}
		status, body := f.req("GET", path, f.viewer, nil)
		if status != http.StatusOK {
			t.Fatalf("grid %s: %d %s", path, status, body)
		}
		var top map[string]json.RawMessage
		var g gridRead
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(body, &g)
		return top, g
	}
	metricOf := func(key string) string { id, _, _ := strings.Cut(key, ":"); return id }

	for _, scope := range []string{"", fmt.Sprintf(`{%q:"2026-02"}`, f.period)} {
		full := f.grid(f.viewer, f.plan, scope)
		metrics := map[string]bool{}
		for k := range full.Cells {
			metrics[metricOf(k)] = true
		}
		if len(metrics) < 2 {
			t.Fatalf("scope %q: the plan grid has %d metrics with cells, want several", scope, len(metrics))
		}

		// Cells only: the same cells and totals, no metadata.
		top, cellsOnly := raw("&fields=cells", scope)
		for _, key := range []string{"all_dimensions", "all_metrics", "access_rules"} {
			if _, ok := top[key]; ok {
				t.Errorf("scope %q: fields=cells answered %s", scope, key)
			}
		}
		if string(top["metrics"]) != "[]" || string(top["dimensions"]) != "[]" {
			t.Errorf("scope %q: metrics %s, dimensions %s, want both empty", scope, top["metrics"], top["dimensions"])
		}
		if len(cellsOnly.Cells) != len(full.Cells) {
			t.Errorf("scope %q: %d cells, the whole read %d", scope, len(cellsOnly.Cells), len(full.Cells))
		}
		for k, want := range full.Cells {
			if got, ok := cellsOnly.Cells[k]; !ok || got != want {
				t.Errorf("scope %q: %s = %v (present=%v), the whole read %v", scope, k, got, ok, want)
			}
		}

		// One shown metric: its cells and total alone, the same values.
		var shown string
		for id := range metrics {
			shown = id
			break
		}
		_, one := raw("&fields=cells&metric_ids="+shown, scope)
		compared := 0
		for k, want := range full.Cells {
			if metricOf(k) != shown {
				continue
			}
			compared++
			if got, ok := one.Cells[k]; !ok || got != want {
				t.Errorf("scope %q: %s = %v (present=%v), the whole read %v", scope, k, got, ok, want)
			}
		}
		for k := range one.Cells {
			if metricOf(k) != shown {
				t.Errorf("scope %q: %s of a metric the widget does not show was read", scope, k)
			}
		}
		if compared == 0 {
			t.Errorf("scope %q: no cell of %s compared", scope, shown)
		}
		if want, ok := full.Totals[shown]; ok && one.Totals[shown] != want {
			t.Errorf("scope %q: total %v, the whole read %v", scope, one.Totals[shown], want)
		}

		// A metric not on the grid is no narrowing; metric_ids without
		// fields=cells changes nothing.
		if _, g := raw("&fields=cells&metric_ids=00000000-0000-0000-0000-000000000000", scope); len(g.Cells) != len(full.Cells) {
			t.Errorf("scope %q: unknown metric: %d cells, the whole read %d", scope, len(g.Cells), len(full.Cells))
		}
		if top, g := raw("&metric_ids="+shown, scope); len(g.Cells) != len(full.Cells) || len(top["all_dimensions"]) == 0 {
			t.Errorf("scope %q: metric_ids alone: %d cells (whole read %d), all_dimensions %d bytes", scope, len(g.Cells), len(full.Cells), len(top["all_dimensions"]))
		}
	}
}
