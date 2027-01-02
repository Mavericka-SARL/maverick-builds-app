package gateway

// Provider-hosted execution (docs/ADVISOR_FORECASTING_PLAN.md, D19): a custom
// algorithm registered to run in the AI provider's sandbox. The engine sends
// a batch of series here, as for a remote method; the gateway, which alone
// holds the AI key, sends the tenant's code with the batch to OpenAI's code
// interpreter. The program is fixed: the code, then a runner that calls its
// forecast() and prints the answer between markers. An answer is taken only
// if the provider ran that exact program and the answer came from its output,
// not from the model's words; even so the provider's environment is not ours,
// so the result is marked not reproducible. Every call is logged and counted
// toward the AI Advisor's limits.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
)

const (
	providerMarkStart = "<<<MVX>>>"
	providerMarkEnd   = "<<<END>>>"
	providerMaxSeries = 200
	providerMaxBytes  = 512 << 10
)

// providerProgram is what the provider runs: the tenant's code, then the
// runner, with the batch inside it.
func providerProgram(code string, payload json.RawMessage) string {
	data, _ := json.Marshal(string(payload))
	return "import json\n" +
		"DATA = json.loads(" + string(data) + ")\n\n" +
		strings.TrimRight(code, "\n") + "\n\n" +
		`def __mvx_run():
    series = DATA["series"]
    levels = [int(x) for x in DATA.get("levels") or []]
    answer = forecast([[float(v) for v in s["values"]] for s in series], int(DATA["horizon"]), int(DATA.get("season_length") or 1), levels)
    out = []
    for s, a in zip(series, answer):
        item = {"id": s["id"], "mean": [float(v) for v in a["mean"]]}
        for lv in levels:
            lo, hi = a.get("lo") or {}, a.get("hi") or {}
            item.setdefault("lo", {})[str(lv)] = [float(v) for v in lo.get(lv, lo.get(str(lv), []))]
            item.setdefault("hi", {})[str(lv)] = [float(v) for v in hi.get(lv, hi.get(str(lv), []))]
        out.append(item)
    print("` + providerMarkStart + `" + json.dumps({"series": out}) + "` + providerMarkEnd + `")

__mvx_run()
`
}

// normaliseCode compares programs line by line, trailing spaces aside.
func normaliseCode(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// providerRun sends program to OpenAI's code interpreter and returns the
// output it printed between the markers, and whether the code it ran was the
// program sent.
func providerRun(ctx context.Context, baseURL, apiKey, model, program string) (string, bool, error) {
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	body, _ := json.Marshal(map[string]any{
		"model":       model,
		"tools":       []map[string]any{{"type": "code_interpreter", "container": map[string]any{"type": "auto"}}},
		"tool_choice": "required",
		"include":     []string{"code_interpreter_call.outputs"},
		"instructions": "You run Python for a forecasting engine. Run the user's program exactly as given, as one piece of code, " +
			"without changing, shortening or splitting it, and do not run anything else. Then answer only: done.",
		"input": program,
	})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/responses", bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false, errors.New("the AI provider could not be reached")
	}
	defer resp.Body.Close() //nolint:errcheck
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return "", false, fmt.Errorf("the AI provider answered %d: %s", resp.StatusCode, scrubKey(cutText(e.Error.Message, 300)))
	}
	var out struct {
		Output []struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Outputs []struct {
				Type string `json:"type"`
				Logs string `json:"logs"`
			} `json:"outputs"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", false, errors.New("the AI provider's answer could not be read")
	}
	want := normaliseCode(program)
	matched := false
	for _, item := range out.Output {
		if item.Type != "code_interpreter_call" {
			continue
		}
		if normaliseCode(item.Code) != want {
			continue
		}
		matched = true
		for _, o := range item.Outputs {
			if o.Type != "logs" {
				continue
			}
			if i := strings.Index(o.Logs, providerMarkStart); i >= 0 {
				rest := o.Logs[i+len(providerMarkStart):]
				if j := strings.Index(rest, providerMarkEnd); j >= 0 {
					return rest[:j], true, nil
				}
			}
		}
	}
	if !matched {
		return "", false, errors.New("the AI provider did not run the code as it was given, so its answer is not taken")
	}
	return "", true, errors.New("the code ran at the AI provider but printed no answer: it may have failed there")
}

// scrubKey hides anything that looks like an API key in a provider's error.
func scrubKey(s string) string {
	for _, p := range []string{"sk-", "key-"} {
		for {
			i := strings.Index(s, p)
			if i < 0 {
				break
			}
			j := i + len(p)
			for j < len(s) && s[j] != ' ' && s[j] != '.' && s[j] != ',' {
				j++
			}
			s = s[:i] + "[key]" + s[j:]
		}
	}
	return s
}

// providerSpecOf is the code of method for a held job: a forecast's custom
// method that runs at the provider, or the custom algorithm a test job tests.
func providerSpecOf(job *services.Job, method string) (string, error) {
	var in struct {
		Custom map[string]services.CustomSpec `json:"custom_methods"`
		Test   *struct {
			Code     string `json:"code"`
			RunsIn   string `json:"runs_in"`
			MethodID string `json:"method_id"`
		} `json:"custom"`
	}
	if err := json.Unmarshal(job.Input, &in); err != nil {
		return "", errors.New("the job's input is not readable")
	}
	if sp, ok := in.Custom[method]; ok && sp.RunsIn == "provider" {
		return sp.Code, nil
	}
	if job.Kind == "custom_test" && in.Test != nil && in.Test.RunsIn == "provider" && in.Test.MethodID == method {
		return in.Test.Code, nil
	}
	return "", fmt.Errorf("%s is not an algorithm of this job that runs at the AI provider", method)
}

// providerRoute answers POST /v1/jobs/{id}/provider/{method}: one batch of a
// held job's series forecast by method at the AI provider.
func (s *Services) providerRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	h := s.h
	ctx := hj.ctx
	method := r.PathValue("method")
	if off := h.providerCodeOff(); off != "" {
		jsonErr(w, errors.New(off), http.StatusForbidden)
		return
	}
	code, err := providerSpecOf(hj.job, method)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, providerMaxBytes))
	if err != nil {
		jsonErr(w, fmt.Errorf("a batch is at most %d KB", providerMaxBytes>>10), http.StatusRequestEntityTooLarge)
		return
	}
	var batch struct {
		Horizon int `json:"horizon"`
		Levels  []int
		Series  []struct {
			ID     string    `json:"id"`
			Values []float64 `json:"values"`
		} `json:"series"`
	}
	if err := json.Unmarshal(payload, &batch); err != nil || batch.Horizon < 1 || len(batch.Series) == 0 {
		jsonErr(w, errors.New("the batch needs a horizon and series"), http.StatusBadRequest)
		return
	}
	if len(batch.Series) > providerMaxSeries {
		jsonErr(w, fmt.Errorf("a batch is at most %d series", providerMaxSeries), http.StatusBadRequest)
		return
	}
	customerID := h.customerOfApplication(ctx, hj.job.ApplicationID)
	logCall := func(status string, matched bool, bytesIn int, errText string) {
		_, _ = h.db.Exec(ctx, `INSERT INTO service.provider_call (customer_id, method_id, job_id, model_id, status, series, bytes_out, bytes_in, code_matched, error)
			VALUES ($1::uuid, $2, $3::uuid, NULLIF($4, '')::uuid, $5, $6, $7, $8, $9, $10)`, customerID, method, hj.job.ID, hj.job.ModelID,
			status, len(batch.Series), len(payload), bytesIn, matched, errText)
	}
	key, err := h.chooseAdvisorKey(ctx, customerID, hj.job.ApplicationID)
	if err != nil || key.Source == "none" {
		logCall("failed", false, 0, "no AI key")
		jsonErr(w, errors.New("algorithms that run at the AI provider use the AI Advisor's key, and none is set"), http.StatusServiceUnavailable)
		return
	}
	if key.Provider != "openai" {
		logCall("failed", false, 0, "not an OpenAI key")
		jsonErr(w, errors.New("algorithms that run at the AI provider need the AI Advisor's key to be OpenAI's"), http.StatusServiceUnavailable)
		return
	}
	if err := h.takeAdvisorCall(ctx, key, hj.job.ApplicationID); err != nil {
		logCall("failed", false, 0, err.Error())
		jsonErr(w, err, http.StatusTooManyRequests)
		return
	}
	out, matched, err := providerRun(ctx, s.cfg.ProviderBaseURL, key.apiKey, firstNonEmpty(key.Model, defaultModel("openai")), providerProgram(code, payload))
	if err != nil {
		logCall("failed", matched, len(out), err.Error())
		jsonErr(w, err, http.StatusBadGateway)
		return
	}
	var ans struct {
		Series []struct {
			ID   string               `json:"id"`
			Mean []float64            `json:"mean"`
			Lo   map[string][]float64 `json:"lo"`
			Hi   map[string][]float64 `json:"hi"`
		} `json:"series"`
	}
	if err := json.Unmarshal([]byte(out), &ans); err != nil || len(ans.Series) != len(batch.Series) {
		logCall("failed", true, len(out), "the answer is not one forecast per series")
		jsonErr(w, errors.New("the code's answer is not one forecast per series"), http.StatusBadGateway)
		return
	}
	for _, a := range ans.Series {
		if len(a.Mean) != batch.Horizon {
			logCall("failed", true, len(out), "a forecast has the wrong length")
			jsonErr(w, fmt.Errorf("a forecast has %d values, not %d", len(a.Mean), batch.Horizon), http.StatusBadGateway)
			return
		}
		for _, v := range a.Mean {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				logCall("failed", true, len(out), "a forecast is not a number")
				jsonErr(w, errors.New("a forecast value is not a number"), http.StatusBadGateway)
				return
			}
		}
	}
	logCall("ok", true, len(out), "")
	s.log.Info().Str("job", hj.job.ID).Str("method", method).Int("series", len(batch.Series)).Msg("ran at the AI provider")
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"series":`+jsonField(out, "series")+`,"provider":"OpenAI","reproducible":false}`)
}

// jsonField is one field of a JSON object, as JSON.
func jsonField(raw, field string) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m[field] == nil {
		return "null"
	}
	return string(m[field])
}
