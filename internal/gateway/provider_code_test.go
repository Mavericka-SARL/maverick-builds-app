package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// standInInterpreter is a stand-in for OpenAI's Responses API with the code
// interpreter. It reads the batch from the program it is sent and answers
// each series' last value, as if it had run it; in mode "changed" it runs a
// changed program, in mode "words" it only writes the answer in its message.
type standInInterpreter struct {
	mu   sync.Mutex
	mode string
	keys []string
}

func (s *standInInterpreter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input string `json:"input"`
		Tools []struct {
			Type string `json:"type"`
		} `json:"tools"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &req)
	s.mu.Lock()
	mode := s.mode
	s.keys = append(s.keys, r.Header.Get("Authorization"))
	s.mu.Unlock()
	if len(req.Tools) != 1 || req.Tools[0].Type != "code_interpreter" {
		http.Error(w, `{"error":{"message":"no code interpreter"}}`, http.StatusBadRequest)
		return
	}
	start := strings.Index(req.Input, "DATA = json.loads(") + len("DATA = json.loads(")
	end := strings.Index(req.Input[start:], ")\n") + start
	var text string
	_ = json.Unmarshal([]byte(req.Input[start:end]), &text)
	var batch struct {
		Horizon int `json:"horizon"`
		Series  []struct {
			ID     string    `json:"id"`
			Values []float64 `json:"values"`
		} `json:"series"`
	}
	_ = json.Unmarshal([]byte(text), &batch)
	var out []map[string]any
	for _, s := range batch.Series {
		mean := make([]float64, batch.Horizon)
		for i := range mean {
			mean[i] = s.Values[len(s.Values)-1]
		}
		out = append(out, map[string]any{"id": s.ID, "mean": mean})
	}
	answer, _ := json.Marshal(map[string]any{"series": out})
	printed := providerMarkStart + string(answer) + providerMarkEnd + "\n"
	items := []map[string]any{}
	switch mode {
	case "words":
		items = append(items, map[string]any{"type": "message", "content": []map[string]any{{"type": "output_text", "text": printed}}})
	case "changed":
		items = append(items, map[string]any{"type": "code_interpreter_call", "code": req.Input + "\nprint('and something else')",
			"outputs": []map[string]any{{"type": "logs", "logs": printed}}})
	default:
		items = append(items, map[string]any{"type": "code_interpreter_call", "code": req.Input,
			"outputs": []map[string]any{{"type": "logs", "logs": printed}}},
			map[string]any{"type": "message", "content": []map[string]any{{"type": "output_text", "text": "done"}}})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"output": items})
}

// Provider-hosted execution (D19): off unless the server turns it on; a
// custom algorithm registered to run at the provider is tested and run there
// through the gateway with the AI Advisor's key; the answer is taken only
// from the exact program's output; every call is logged and counted.
// Requirements: DEP-04, FCT-01, SEC-03
func TestProviderCode(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "provider-code-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	code := "def forecast(series, horizon, season_length, levels):\n    return [{'mean': [s[-1]] * horizon} for s in series]\n"

	off := setupServiceDemo(t)
	if status, _ := off.req("POST", "/api/forecasting/custom-methods", off.dev, map[string]any{"model_id": off.modelID, "name": "Last",
		"code": code, "runs_in": "provider"}); status != http.StatusForbidden {
		t.Fatalf("registered with provider-hosted algorithms off: %d", status)
	}

	ai := &standInInterpreter{}
	srv := httptest.NewServer(ai)
	t.Cleanup(srv.Close)
	d := setupServiceDemoWith(t, ServicesConfig{ProviderCode: true, ProviderBaseURL: srv.URL})
	q := "?model_id=" + d.modelID
	got := d.call("GET", "/api/forecasting/custom-methods"+q, d.dev, nil)
	if got["provider_allowed"] != true || got["sandbox_allowed"] != false {
		t.Fatalf("what may be registered: %v", got)
	}
	d.call("PUT", "/api/developer/advisor-key"+q, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-provider-test"})
	m := d.call("POST", "/api/forecasting/custom-methods", d.dev, map[string]any{"model_id": d.modelID, "name": "Last", "code": code,
		"min_history": 2, "runs_in": "provider"})
	if m["runs_in"] != "provider" {
		t.Fatalf("the registration: %v", m)
	}
	method := m["method_id"].(string)
	cat := map[string]any{"engine": map[string]any{"version": "test"}, "adapters": []string{"remote", "provider"},
		"methods": []map[string]any{{"id": "seasonal_naive", "category": "baseline", "version": "statsforecast==test+adapter.1"}}, "reconciliation": []any{}}
	d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "plain", "version": "test", "wait_seconds": 0, "catalogue": cat})
	started := d.call("POST", "/api/forecasting/custom-methods/"+idOf(m)+"/test"+q, d.dev, map[string]any{})
	status, claimed := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "plain", "version": "test", "wait_seconds": 1, "catalogue": cat})
	if status != http.StatusOK || idOf(claimed["job"].(map[string]any)) != started["job_id"] {
		t.Fatalf("an engine without a sandbox did not get the provider test: %d %v", status, claimed)
	}
	job, grant := started["job_id"].(string), claimed["grant"].(string)
	batch := map[string]any{"horizon": 3, "season_length": 12, "levels": []int{}, "series": []map[string]any{{"id": "s1", "values": []float64{1, 2, 7}}}}
	call := func() (int, map[string]any) {
		return d.worker("/v1/jobs/"+job+"/provider/"+method, testForecastingToken, grant, batch)
	}

	status, out := call()
	series, _ := out["series"].([]any)
	if status != http.StatusOK || len(series) != 1 || fmt.Sprint(series[0].(map[string]any)["mean"]) != "[7 7 7]" || out["reproducible"] != false {
		t.Fatalf("an exact run: %d %v", status, out)
	}
	ai.mode = "changed"
	if status, out := call(); status != http.StatusBadGateway || !strings.Contains(fmt.Sprint(out["error"]), "did not run the code as it was given") {
		t.Fatalf("a changed program: %d %v", status, out)
	}
	ai.mode = "words"
	if status, out := call(); status != http.StatusBadGateway {
		t.Fatalf("an answer only in words: %d %v", status, out)
	}
	if len(ai.keys) != 3 || ai.keys[0] != "Bearer sk-provider-test" {
		t.Fatalf("the key the provider got: %v", ai.keys)
	}
	var ok, failed, matched int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE status = 'ok'), count(*) FILTER (WHERE status = 'failed'),
		count(*) FILTER (WHERE code_matched) FROM service.provider_call WHERE method_id = $1`, method).Scan(&ok, &failed, &matched); err != nil || ok != 1 || failed != 2 || matched != 1 {
		t.Fatalf("the calls logged: ok %d failed %d matched %d %v", ok, failed, matched, err)
	}
	var calls int
	if err := d.pool.QueryRow(context.Background(), `SELECT COALESCE(sum(calls), 0) FROM service.advisor_usage WHERE application_id = $1::uuid`, d.appID).Scan(&calls); err != nil || calls != 3 {
		t.Fatalf("calls counted toward the AI Advisor's limits: %d %v", calls, err)
	}
}
