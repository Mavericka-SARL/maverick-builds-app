package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The model check names a Forecast widget whose settings name a metric its
// grid no longer holds (taken off the grid after the widget was set up), as
// it names a widget pinning members business users maintain: the metric's
// removal checked only formulas, and the widget then offered less without a
// word (owner, 2026-12-30).
func TestModelCheckNamesStaleForecastSettings(t *testing.T) {
	d := setupServiceDemo(t)
	d.forecastWidgetDemo(t)
	findings := func() []map[string]any {
		t.Helper()
		status, raw := d.req("GET", "/api/developer/model-check?revision_id="+d.revID, d.dev, nil)
		if status != http.StatusOK {
			t.Fatalf("model check: %d %s", status, raw)
		}
		var rep struct {
			Findings []map[string]any `json:"findings"`
		}
		_ = json.Unmarshal(raw, &rep)
		var out []map[string]any
		for _, f := range rep.Findings {
			if f["rule"] == "service_refs" {
				out = append(out, f)
			}
		}
		return out
	}
	if got := findings(); len(got) != 0 {
		t.Fatalf("before any change: %v", got)
	}
	if status, raw := d.req("DELETE", "/api/developer/grids/"+d.gridID+"/metrics/"+d.metric["units"], d.dev, nil); status != http.StatusOK && status != http.StatusNoContent {
		t.Fatalf("take units off the grid: %d %s", status, raw)
	}
	got := findings()
	if len(got) != 1 {
		t.Fatalf("after units left the grid: %v", got)
	}
	msg, _ := got[0]["message"].(string)
	if !strings.Contains(msg, "as the metric forecast, which grid") || !strings.Contains(msg, "Forecast widget") {
		t.Errorf("the finding: %s", msg)
	}
}
