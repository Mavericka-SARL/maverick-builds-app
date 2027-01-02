package gateway

import (
	"net/http"
	"testing"
)

// Pretrained methods (stage 5b of docs/ADVISOR_FORECASTING_PLAN.md) run on
// their own engine beside the core one: the library is both engines'
// methods together, a job needing Chronos is given only to the worker whose
// library holds it, a job needing nothing special to either, and once no
// running engine holds Chronos a run asking for it is refused.
// Requirements: DEP-04, FCT-03
func TestPretrainedRouting(t *testing.T) {
	d := setupServiceDemo(t)
	core := map[string]any{"engine": map[string]any{"version": "test"},
		"methods": []map[string]any{
			{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"},
			{"id": "auto_ets", "category": "statistical", "version": "statsforecast==test+adapter.1"}},
		"reconciliation": []map[string]any{{"id": "bottom_up", "category": "reconciliation", "version": "hierarchicalforecast==test+adapter.1"}}}
	pretrained := map[string]any{"engine": map[string]any{"version": "test"},
		"methods": []map[string]any{
			{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"},
			{"id": "auto_ets", "category": "statistical", "version": "statsforecast==test+adapter.1"},
			{"id": "chronos_bolt_small", "category": "pretrained", "version": "chronos-forecasting==test+adapter.1;weights@test"}},
		"reconciliation": []map[string]any{{"id": "bottom_up", "category": "reconciliation", "version": "hierarchicalforecast==test+adapter.1"}}}
	claim := func(worker string, cat map[string]any) (int, map[string]any) {
		return d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": worker, "version": "test", "wait_seconds": 0, "catalogue": cat})
	}
	if status, _ := claim("core-1", core); status != http.StatusNoContent {
		t.Fatalf("core claim: %d", status)
	}
	if status, _ := claim("pt-1", pretrained); status != http.StatusNoContent {
		t.Fatalf("pretrained claim: %d", status)
	}
	lib := d.call("GET", "/api/forecasting/library?model_id="+d.modelID, d.dev, nil)
	found := false
	for _, m := range lib["methods"].([]any) {
		if m.(map[string]any)["id"] == "chronos_bolt_small" {
			found = true
		}
	}
	if !found || lib["engine_versions"] != 2.0 {
		t.Fatalf("the library of both engines: chronos %v, engines %v", found, lib["engine_versions"])
	}

	status, job := d.startForecast(d.dev, "chronos", d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"chronos_bolt_small"}})))
	if status != http.StatusCreated {
		t.Fatalf("a Chronos forecast: %d %v", status, job)
	}
	if req, _ := job["requires"].([]any); len(req) != 1 || req[0] != "chronos_bolt_small" {
		t.Errorf("what it requires: %v", job["requires"])
	}
	if status, out := claim("core-1", core); status != http.StatusNoContent {
		t.Fatalf("the core engine claimed the Chronos job: %d %v", status, out)
	}
	status, got := claim("pt-1", pretrained)
	if status != http.StatusOK || idOf(got["job"].(map[string]any)) != idOf(job) {
		t.Fatalf("the pretrained engine did not get it: %d %v", status, got)
	}

	// A job needing nothing special goes to either.
	if status, out := d.startForecast(d.dev, "plain", d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"auto_ets"}}))); status != http.StatusCreated {
		t.Fatalf("a plain forecast: %d %v", status, out)
	}
	if status, _ := claim("core-1", core); status != http.StatusOK {
		t.Errorf("the core engine did not get the plain job: %d", status)
	}

	// No running engine holds Chronos: refused at once.
	if _, err := d.pool.Exec(t.Context(), `DELETE FROM platform.service_worker WHERE worker_id = 'pt-1'`); err != nil {
		t.Fatal(err)
	}
	if status, out := d.startForecast(d.dev, "chronos-2", d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"chronos_bolt_small"}}))); status != http.StatusBadRequest {
		t.Errorf("Chronos with only the core engine running: %d %v, want 400", status, out)
	}
}
