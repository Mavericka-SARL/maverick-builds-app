package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Remote methods (stage 5c of docs/ADVISOR_FORECASTING_PLAN.md): a developer
// registers one with its credential, which no answer, library, job or log
// ever holds; it runs only once tested and turned on in the model; the
// engine's call goes through the gateway, only for the job's own methods at
// the version the job started with; a change needs a new test; a retired
// one is refused; a business user is kept out; every call is logged.
// Requirements: DEP-04, LIB-02, LIB-03, SEC-03
func TestRemoteMethods(t *testing.T) {
	t.Setenv("DEV_MODE", "true")
	t.Setenv("INTEGRATION_CRED_KEY", "a-test-key-of-thirty-two-bytes-or-more!!")
	var mu sync.Mutex
	var received []map[string]any
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k-123" || r.Header.Get("X-Forecast-Protocol") != "mvx-forecast/1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error": "wrong key"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var p struct {
			Horizon int `json:"horizon"`
			Series  []struct {
				ID     string    `json:"id"`
				Values []float64 `json:"values"`
			} `json:"series"`
		}
		_ = json.Unmarshal(raw, &p)
		var all map[string]any
		_ = json.Unmarshal(raw, &all)
		mu.Lock()
		received = append(received, all)
		mu.Unlock()
		out := []map[string]any{}
		for _, s := range p.Series {
			last := s.Values[len(s.Values)-1]
			mean, lo, hi := []float64{}, []float64{}, []float64{}
			for k := 0; k < p.Horizon; k++ {
				mean, lo, hi = append(mean, last), append(lo, last-1), append(hi, last+1)
			}
			out = append(out, map[string]any{"id": s.ID, "mean": mean, "lo": map[string]any{"80": lo}, "hi": map[string]any{"80": hi}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"series": out})
	}))
	defer remote.Close()

	d := setupServiceDemo(t)
	catalogue := map[string]any{"engine": map[string]any{"version": "test"}, "adapters": []string{"remote"},
		"methods": []map[string]any{
			{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"},
			{"id": "auto_ets", "category": "statistical", "version": "statsforecast==test+adapter.1"}},
		"reconciliation": []any{}}
	claim := func() (int, map[string]any) {
		return d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": catalogue})
	}
	if status, _ := claim(); status != http.StatusNoContent {
		t.Fatalf("claim: %d", status)
	}
	base := "/api/forecasting/remote-methods"
	q := "?model_id=" + d.modelID
	reg := d.call("POST", base, d.dev, map[string]any{"model_id": d.modelID, "name": "Drift", "provider": "Example Analytics",
		"retention": "Kept 30 days", "endpoint": remote.URL + "/forecast", "auth_header": "X-API-Key", "secret": "k-123",
		"levels": []int{80}, "min_history": 2, "max_series_per_call": 2})
	regID := idOf(reg)
	if reg["method_id"] != "remote_drift" || reg["credential_set"] != true || reg["version"] != 1.0 {
		t.Fatalf("the registration: %v", reg)
	}
	if raw, _ := json.Marshal(reg); strings.Contains(string(raw), "k-123") {
		t.Fatalf("the answer holds the credential: %s", raw)
	}
	for _, who := range []string{d.westRep, d.ro} {
		if status, _ := d.req("GET", base+q, who, nil); status != http.StatusForbidden {
			t.Errorf("%s lists remote methods: %d, want 403", who, status)
		}
	}
	forecastWith := func(key string) (int, map[string]any) {
		return d.startForecast(d.dev, key, d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"remote_drift"}})))
	}
	if status, out := forecastWith("before-test"); status != http.StatusBadRequest {
		t.Errorf("a run before the test: %d %v, want 400", status, out)
	}

	tested := d.call("POST", base+"/"+regID+"/test"+q, d.dev, map[string]any{})
	if tested["passed"] != true {
		t.Fatalf("the test: %v", tested)
	}
	var lib map[string]any
	lib = d.call("GET", "/api/forecasting/library"+q, d.dev, nil)
	var entry map[string]any
	for _, m := range lib["methods"].([]any) {
		if mm := m.(map[string]any); mm["id"] == "remote_drift" {
			entry = mm
		}
	}
	if entry == nil || entry["data_leaves"] != true || entry["provider"] != "Example Analytics" ||
		entry["setting"].(map[string]any)["enabled"] != false {
		t.Fatalf("the library's entry: %v", entry)
	}
	if raw, _ := json.Marshal(lib); strings.Contains(string(raw), "k-123") || strings.Contains(string(raw), "/forecast") {
		t.Errorf("the library holds the credential or the endpoint's path: %s", raw)
	}
	if status, out := forecastWith("off"); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "off in this model") {
		t.Errorf("a run while it is off in the model: %d %v", status, out)
	}

	d.call("PUT", "/api/forecasting/library/remote_drift"+q, d.dev, map[string]any{"enabled": true})
	status, job := forecastWith("on")
	if status != http.StatusCreated {
		t.Fatalf("a run once on: %d %v", status, job)
	}
	if raw, _ := json.Marshal(job); strings.Contains(string(raw), "k-123") || strings.Contains(string(raw), remote.URL) {
		t.Errorf("the job holds the credential or the endpoint: %s", raw)
	}
	if req, _ := job["requires"].([]any); len(req) != 1 || req[0] != "adapter:remote" {
		t.Errorf("what it requires: %v", job["requires"])
	}
	status, got := claim()
	if status != http.StatusOK {
		t.Fatalf("claim: %d %v", status, got)
	}
	jobID, grant := idOf(got["job"].(map[string]any)), got["grant"].(string)
	payload := map[string]any{"protocol": "mvx-forecast/1", "horizon": 2, "season_length": 4, "levels": []int{80},
		"series": []map[string]any{{"id": "s1", "values": []float64{1, 2, 3}}, {"id": "s2", "values": []float64{5, 6, 7}}}}
	if status, out := d.worker("/v1/jobs/"+jobID+"/remote/remote_drift", testForecastingToken, grant, payload); status != http.StatusOK ||
		len(out["series"].([]any)) != 2 {
		t.Fatalf("the engine's remote call: %d %v", status, out)
	}
	if status, _ := d.worker("/v1/jobs/"+jobID+"/remote/remote_other", testForecastingToken, grant, payload); status != http.StatusForbidden {
		t.Errorf("a remote method the job does not use: %d, want 403", status)
	}
	big := map[string]any{"series": []map[string]any{{"id": "a"}, {"id": "b"}, {"id": "c"}}}
	if status, _ := d.worker("/v1/jobs/"+jobID+"/remote/remote_drift", testForecastingToken, grant, big); status != http.StatusBadRequest {
		t.Errorf("more series than the registration takes in one call: %d, want 400", status)
	}
	calls := d.call("GET", base+"/"+regID+"/calls"+q, d.dev, nil)["calls"].([]any)
	if len(calls) != 2 || calls[0].(map[string]any)["job_id"] != jobID || calls[1].(map[string]any)["job_id"] != nil {
		t.Errorf("the call log: %v", calls)
	}

	// A change of what it is called with: a new version, untested.
	changed := d.call("PUT", base+"/"+regID+q, d.dev, map[string]any{"name": "Drift", "provider": "Example Analytics",
		"endpoint": remote.URL + "/v2", "auth_header": "X-API-Key", "levels": []int{80}, "min_history": 2, "max_series_per_call": 2})
	if changed["version"] != 2.0 || changed["credential_set"] != true {
		t.Fatalf("the change: %v", changed)
	}
	if status, _ := d.worker("/v1/jobs/"+jobID+"/remote/remote_drift", testForecastingToken, grant, payload); status != http.StatusPreconditionFailed {
		t.Errorf("a call after the method changed: %d, want 412", status)
	}
	if status, out := forecastWith("changed"); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "test it again") {
		t.Errorf("a run after a change: %d %v", status, out)
	}
	// A wrong credential fails its test.
	d.call("PUT", base+"/"+regID+q, d.dev, map[string]any{"name": "Drift", "provider": "Example Analytics",
		"endpoint": remote.URL + "/v2", "auth_header": "X-API-Key", "secret": "wrong", "levels": []int{80}, "min_history": 2, "max_series_per_call": 2})
	if failed := d.call("POST", base+"/"+regID+"/test"+q, d.dev, map[string]any{}); failed["passed"] != false ||
		!strings.Contains(failed["result"].(map[string]any)["error"].(string), "401") {
		t.Errorf("a test with a wrong credential: %v", failed)
	}
	d.call("POST", base+"/"+regID+"/retire"+q, d.dev, map[string]any{})
	if status, out := forecastWith("retired"); status != http.StatusBadRequest {
		t.Errorf("a run of a retired method: %d %v", status, out)
	}
	var audits int
	_ = d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit.audit_event WHERE event_type = 'remote_method.changed' AND resource_id = $1`, regID).Scan(&audits)
	var leaked int
	_ = d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit.audit_event WHERE metadata::text LIKE '%k-123%'`).Scan(&leaked)
	if audits < 5 || leaked != 0 {
		t.Errorf("audit events: %d, holding the credential: %d", audits, leaked)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) < 2 || received[0]["test"] != true {
		t.Errorf("what the remote service received: %d calls", len(received))
	}
}
