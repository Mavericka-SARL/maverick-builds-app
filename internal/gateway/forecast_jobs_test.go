package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"
)

// Forecast jobs as the console starts them (stage 2 of
// docs/ADVISOR_FORECASTING_PLAN.md): the method library the running engine
// reports, the typed request, idempotency, quotas, and what a read tells a
// forecast about the things it names.

// testCatalogue is a worker's library, as the engine sends it with a claim.
var testCatalogue = map[string]any{
	"engine": map[string]any{"version": "test"},
	"methods": []map[string]any{
		{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"},
		{"id": "auto_ets", "category": "statistical", "version": "statsforecast==test+adapter.1"},
	},
	"reconciliation": []map[string]any{{"id": "bottom_up", "category": "reconciliation", "version": "hierarchicalforecast==test+adapter.1"}},
	"accuracy":       []map[string]any{{"id": "mape", "name": "MAPE"}, {"id": "wape", "name": "WAPE"}, {"id": "bias", "name": "Bias"}},
}

// startForecast posts a job as persona with an optional Idempotency-Key.
func (d *serviceDemo) startForecast(persona, key string, body map[string]any) (int, map[string]any) {
	d.t.Helper()
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, d.srv.URL+"/api/forecasting/jobs", bytes.NewReader(buf))
	req.Header.Set("X-Dev-User", persona)
	req.Header.Set("X-App-Id", d.appID)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (d *serviceDemo) forecastBody(input map[string]any) map[string]any {
	return map[string]any{"model_id": d.modelID, "kind": "forecast", "input": input}
}

func (d *serviceDemo) unitsForecast(extra map[string]any) map[string]any {
	in := map[string]any{"target": map[string]any{"grid_id": d.gridID, "metric_id": d.metric["units"]}, "horizon": 2}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

// Requirements: FCT-01, MAN-03, OPS-01
func TestForecastJobRequests(t *testing.T) {
	d := setupServiceDemo(t)

	// A running worker that says what it offers.
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": testCatalogue}); status != http.StatusNoContent {
		t.Fatalf("claim with nothing queued: %d %v", status, out)
	}
	methods := d.call("GET", "/api/forecasting/methods", d.dev, nil)
	cats, _ := methods["catalogues"].([]any)
	if len(cats) != 1 {
		t.Fatalf("methods: %v, want the one running catalogue", methods)
	}
	cat := cats[0].(map[string]any)["catalogue"].(map[string]any)
	if got := len(cat["methods"].([]any)); got != 2 {
		t.Errorf("catalogue methods: %d, want 2", got)
	}
	if status, _ := d.req("GET", "/api/forecasting/methods", d.westRep, nil); status != http.StatusForbidden {
		t.Errorf("a business user reads the library: %d, want 403", status)
	}

	// The typed request.
	refused := []struct {
		name  string
		input map[string]any
	}{
		{"an unknown field", d.unitsForecast(map[string]any{"horizn": 3})},
		{"no horizon", map[string]any{"target": map[string]any{"grid_id": d.gridID, "metric_id": d.metric["units"]}}},
		{"a method the engine does not offer", d.unitsForecast(map[string]any{"methods": []string{"prophet"}})},
		{"a reconciliation the engine does not offer", d.unitsForecast(map[string]any{"reconcile": map[string]any{"method": "min_trace_ols"}})},
		{"a metric outside the grid", d.unitsForecast(map[string]any{"features": []map[string]any{{"metric_id": d.modelID}}})},
		{"the target as its own feature", d.unitsForecast(map[string]any{"features": []map[string]any{{"metric_id": d.metric["units"]}}})},
		{"fixed with two methods", d.unitsForecast(map[string]any{"selection": "fixed", "methods": []string{"auto_ets", "seasonal_naive"}})},
		{"an interval of 100%", d.unitsForecast(map[string]any{"levels": []int{100}})},
	}
	for _, c := range refused {
		if status, out := d.startForecast(d.dev, "", d.forecastBody(c.input)); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", c.name, status, out)
		}
	}

	// A good one, stored as it was checked.
	body := d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"auto_ets"}, "levels": []int{80}}))
	status, first := d.startForecast(d.dev, "plan-2027-01", body)
	if status != http.StatusCreated {
		t.Fatalf("forecast: %d %v", status, first)
	}
	if in := first["input"].(map[string]any); in["horizon"] != float64(2) || in["target"].(map[string]any)["metric_id"] != d.metric["units"] {
		t.Errorf("stored input: %v", in)
	}
	// The same request with the same key: the same job, not a second.
	status, again := d.startForecast(d.dev, "plan-2027-01", body)
	if status != http.StatusOK || idOf(again) != idOf(first) {
		t.Errorf("repeated with its key: %d %v, want 200 and job %s", status, idOf(again), idOf(first))
	}
	// Another request with that key is refused, not answered with that job.
	other := d.forecastBody(d.unitsForecast(map[string]any{"horizon": 3}))
	if status, out := d.startForecast(d.dev, "plan-2027-01", other); status != http.StatusConflict {
		t.Errorf("the key with another request: %d %v, want 409", status, out)
	}
	if status, _ := d.startForecast(d.dev, "bad key!", body); status != http.StatusBadRequest {
		t.Errorf("a malformed key: %d, want 400", status)
	}
	jobs := d.call("GET", "/api/forecasting/jobs?model_id="+d.modelID, d.dev, nil)["jobs"].([]any)
	if len(jobs) != 1 {
		t.Errorf("jobs: %d, want 1", len(jobs))
	}

	// What the read tells a forecast: identities across revisions, and the
	// read's metrics a formula reads, through metrics outside the read too
	// (margin_pct = margin / revenue, margin = revenue - cost).
	jobID, grant := d.claim("fc-1")
	if jobID != idOf(first) {
		t.Fatalf("claimed %s, want %s", jobID, idOf(first))
	}
	_, _, raw := d.read(jobID, grant, map[string]any{"grid_id": d.gridID,
		"metric_ids": []string{d.metric["revenue"], d.metric["cost"], d.metric["margin_pct"]}})
	var read struct {
		Time struct {
			LineageID string `json:"lineage_id"`
			Periods   []struct {
				LineageID string `json:"lineage_id"`
			} `json:"periods"`
		} `json:"time"`
		Dimensions []struct {
			LineageID string `json:"lineage_id"`
			Members   []struct {
				LineageID string `json:"lineage_id"`
			} `json:"members"`
		} `json:"dimensions"`
		Metrics []struct {
			ID        string   `json:"id"`
			LineageID string   `json:"lineage_id"`
			DependsOn []string `json:"depends_on"`
		} `json:"metrics"`
	}
	b, _ := json.Marshal(raw)
	if err := json.Unmarshal(b, &read); err != nil {
		t.Fatal(err)
	}
	if read.Time.LineageID == "" || len(read.Time.Periods) == 0 || read.Time.Periods[0].LineageID == "" {
		t.Errorf("time without lineage: %+v", read.Time)
	}
	for _, dim := range read.Dimensions {
		if dim.LineageID == "" || len(dim.Members) == 0 || dim.Members[0].LineageID == "" {
			t.Errorf("a dimension without lineage: %+v", dim)
		}
	}
	for _, m := range read.Metrics {
		if m.LineageID == "" {
			t.Errorf("metric %s without lineage", m.ID)
		}
		want := []string(nil)
		if m.ID == d.metric["margin_pct"] {
			want = []string{d.metric["cost"], d.metric["revenue"]}
			slices.Sort(want)
		}
		if !slices.Equal(m.DependsOn, want) {
			t.Errorf("metric %s depends_on %v, want %v", m.ID, m.DependsOn, want)
		}
	}

	// A list leaves results out; the job itself has its result.
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{
		"status": "succeeded", "result": map[string]any{"kind": "forecast", "series": []any{map[string]any{"selected": "auto_ets"}}}}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	listed := d.call("GET", "/api/forecasting/jobs?model_id="+d.modelID, d.dev, nil)["jobs"].([]any)[0].(map[string]any)
	if _, has := listed["result"]; has {
		t.Errorf("a list carries results: %v", listed["result"])
	}
	if got := d.call("GET", "/api/forecasting/jobs/"+jobID, d.dev, nil); got["result"] == nil {
		t.Errorf("the job has no result: %v", got)
	}
}

// Requirements: OPS-01
func TestForecastJobQuota(t *testing.T) {
	d := setupServiceDemoWith(t, ServicesConfig{MaxOpenPerUser: 2})
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "fc-1", "version": "test", "wait_seconds": 0}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	body := func(h int) map[string]any { return d.forecastBody(d.unitsForecast(map[string]any{"horizon": h})) }
	for i, key := range []string{"a", "b"} {
		if status, out := d.startForecast(d.dev, key, body(i+1)); status != http.StatusCreated {
			t.Fatalf("job %d: %d %v", i+1, status, out)
		}
	}
	status, out := d.startForecast(d.dev, "c", body(3))
	if status != http.StatusTooManyRequests {
		t.Fatalf("a third open job: %d %v, want 429", status, out)
	}
	t.Logf("refused: %v", out["error"])
	// A retry of one of the two at the limit still gets its job back.
	if status, out := d.startForecast(d.dev, "a", body(1)); status != http.StatusOK {
		t.Errorf("a retry at the limit: %d %v, want 200", status, out)
	}
}
