package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// Custom methods (stage 5d of docs/ADVISOR_FORECASTING_PLAN.md, D3): off on
// a server whose operator did not set CUSTOM_CODE, and off on the Playground
// and with public sign-up even when set. Where it is on, a developer
// registers code; it runs only once its test in the sandbox passed and a
// developer of the model turned it on; its jobs go only to an engine with a
// sandbox; a business user is kept out.
// Requirements: DEP-04, LIB-02, LIB-03
func TestCustomCode(t *testing.T) {
	code := "import numpy as np\ndef forecast(series, horizon, season_length, levels):\n    return [{'mean': [float(np.mean(y))] * horizon} for y in series]\n"

	// Off by default: nothing can be registered.
	off := setupServiceDemo(t)
	gotOff := off.call("GET", "/api/forecasting/custom-methods?model_id="+off.modelID, off.dev, nil)
	if gotOff["allowed"] != false || !strings.Contains(gotOff["reason"].(string), "CUSTOM_CODE=on") {
		t.Fatalf("by default: %v", gotOff)
	}
	if status, _ := off.req("POST", "/api/forecasting/custom-methods", off.dev, map[string]any{"model_id": off.modelID, "name": "Mean", "code": code}); status != http.StatusForbidden {
		t.Errorf("registering with custom code off: %d, want 403", status)
	}

	d := setupServiceDemoWith(t, ServicesConfig{CustomCode: true})
	// The same settings on the Playground, and with public sign-up: still off.
	for name, signup := range map[string]SignupConfig{"the Playground": {Playground: true}, "public sign-up": {Enabled: true}} {
		svc := NewServices(ServicesConfig{CustomCode: true, ForecastingToken: testForecastingToken, SharedSecret: "test secret"})
		srv := httptest.NewServer(NewHandlerWithDeps(logger.New("test"), d.pool, nil, Deps{Services: svc, Signup: signup}))
		keep := d.srv
		d.srv = srv
		got := d.call("GET", "/api/forecasting/custom-methods?model_id="+d.modelID, d.dev, nil)
		status, _ := d.req("POST", "/api/forecasting/custom-methods", d.dev, map[string]any{"model_id": d.modelID, "name": "Mean", "code": code})
		d.srv = keep
		srv.Close()
		if got["allowed"] != false || status != http.StatusForbidden {
			t.Errorf("CUSTOM_CODE=on on %s: allowed %v, register %d", name, got["allowed"], status)
		}
	}

	withSandbox := map[string]any{"engine": map[string]any{"version": "test"}, "adapters": []string{"remote", "custom"},
		"methods":        []map[string]any{{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"}},
		"reconciliation": []any{}}
	without := map[string]any{"engine": map[string]any{"version": "test"}, "adapters": []string{"remote"},
		"methods":        []map[string]any{{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"}},
		"reconciliation": []any{}}
	claim := func(worker string, cat map[string]any) (int, map[string]any) {
		return d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": worker, "version": "test", "wait_seconds": 0, "catalogue": cat})
	}
	claim("sandboxed", withSandbox)
	claim("plain", without)
	q := "?model_id=" + d.modelID
	if status, _ := d.req("GET", "/api/forecasting/custom-methods"+q, d.westRep, nil); status != http.StatusForbidden {
		t.Errorf("a business user lists custom methods: %d, want 403", status)
	}
	m := d.call("POST", "/api/forecasting/custom-methods", d.dev, map[string]any{"model_id": d.modelID, "name": "Mean", "code": code, "min_history": 2})
	id := idOf(m)
	if m["method_id"] != "custom_mean" || m["version"] != 1.0 {
		t.Fatalf("the registration: %v", m)
	}
	forecast := func(key string) (int, map[string]any) {
		return d.startForecast(d.dev, key, d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"custom_mean"}})))
	}
	if status, out := forecast("untested"); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "has not passed a test") {
		t.Errorf("a run before its test: %d %v", status, out)
	}

	// Its test runs on an engine with the sandbox, not on the other.
	started := d.call("POST", "/api/forecasting/custom-methods/"+id+"/test"+q, d.dev, map[string]any{})
	testJob := started["job_id"].(string)
	if status, _ := claim("plain", without); status != http.StatusNoContent {
		t.Errorf("an engine without the sandbox claimed the test: %d", status)
	}
	status, got := claim("sandboxed", withSandbox)
	if status != http.StatusOK || idOf(got["job"].(map[string]any)) != testJob {
		t.Fatalf("the sandboxed engine did not get the test: %d %v", status, got)
	}
	job := got["job"].(map[string]any)
	if job["kind"] != "custom_test" || !strings.Contains(asJSON(job["input"]), "np.mean") {
		t.Errorf("the test job: %v", job)
	}
	if status, out := d.worker("/v1/jobs/"+testJob+"/finish", testForecastingToken, got["grant"].(string), map[string]any{"status": "succeeded",
		"result": map[string]any{"kind": "custom_test", "passed": true, "version": 1, "ms": 800}}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	list := d.call("GET", "/api/forecasting/custom-methods"+q, d.dev, nil)["custom_methods"].([]any)
	if tv := list[0].(map[string]any)["tested_version"]; tv != 1.0 {
		t.Fatalf("after its test: tested version %v", tv)
	}
	if status, out := forecast("off"); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "off in this model") {
		t.Errorf("a run while it is off in the model: %d %v", status, out)
	}
	d.call("PUT", "/api/forecasting/library/custom_mean"+q, d.dev, map[string]any{"enabled": true})
	status, run := forecast("on")
	if status != http.StatusCreated {
		t.Fatalf("a run once on: %d %v", status, run)
	}
	if req, _ := run["requires"].([]any); len(req) != 1 || req[0] != "adapter:custom" || !strings.Contains(asJSON(run["input"]), "custom_methods") {
		t.Errorf("the run: requires %v", run["requires"])
	}
	if status, _ := claim("plain", without); status != http.StatusNoContent {
		t.Errorf("an engine without the sandbox claimed the run: %d", status)
	}

	// A change of its code: a new version, to test again.
	changed := d.call("PUT", "/api/forecasting/custom-methods/"+id+q, d.dev, map[string]any{"name": "Mean", "code": code + "# v2\n", "min_history": 2})
	if changed["version"] != 2.0 {
		t.Fatalf("the change: %v", changed)
	}
	if status, out := forecast("changed"); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "changed since it was last tested") {
		t.Errorf("a run after a change: %d %v", status, out)
	}
	var audits int
	_ = d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit.audit_event WHERE event_type = 'custom_method.changed' AND resource_id = $1`, id).Scan(&audits)
	if audits < 3 {
		t.Errorf("audit events: %d", audits)
	}
}

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
