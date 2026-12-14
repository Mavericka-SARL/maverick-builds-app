package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A grid losing a dimension is held to its time rules (O182): its time
// dimension cannot go while a metric on it reads along time (PREVIOUS). A
// metric still leaves its grid freely — moving one between grids is a
// removal and an addition.
func TestGridRemovalsAreChecked(t *testing.T) {
	f := setupRollupFixture(t)
	dev := "rollup-test-approver"
	call := func(method, path string, body any) (int, string) {
		t.Helper()
		return doAs(t, f, method, path, dev, f.appID, body)
	}
	must := func(method, path string, body any) string {
		t.Helper()
		status, raw := call(method, path, body)
		if status != http.StatusOK && status != http.StatusCreated {
			t.Fatalf("%s %s: %d %s", method, path, status, raw)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(raw), &out)
		return out.ID
	}
	period := must("POST", "/api/developer/dimensions", map[string]any{"name": "o182_period", "revision_id": f.workingRevID,
		"dimension_type": "time", "time_granularity": "month", "fiscal_year_start_month": 1})
	for _, p := range []struct{ code, start, end string }{{"2026-01", "2026-01-01", "2026-01-31"}, {"2026-02", "2026-02-01", "2026-02-28"}} {
		must("POST", "/api/developer/dimensions/"+period+"/members", map[string]any{"code": p.code, "label": p.code, "period_start": p.start, "period_end": p.end})
	}
	sales := must("POST", "/api/developer/metrics", map[string]any{"name": "o182_sales", "is_input": true, "revision_id": f.workingRevID})
	lag := must("POST", "/api/developer/metrics", map[string]any{"name": "o182_prior", "formula": "PREVIOUS(o182_sales)", "revision_id": f.workingRevID})
	grid := must("POST", "/api/developer/grids", map[string]any{"name": "O182", "revision_id": f.workingRevID})
	for _, p := range []string{"/dimensions/" + period, "/metrics/" + sales, "/metrics/" + lag} {
		must("POST", "/api/developer/grids/"+grid+p, nil)
	}

	status, raw := call("DELETE", "/api/developer/grids/"+grid+"/dimensions/"+period, nil)
	if status != http.StatusBadRequest || !strings.Contains(raw, "TIME_DIMENSION_REQUIRED") {
		t.Errorf("removing the time dimension under a PREVIOUS metric: %d %s, want 400 TIME_DIMENSION_REQUIRED", status, raw)
	}
	must("DELETE", "/api/developer/grids/"+grid+"/metrics/"+lag, nil)
}
