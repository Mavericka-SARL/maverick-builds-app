package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/advisor"
	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

const testAdvisorToken = "test-advisor-token"

// scriptedAI is a stand-in OpenAI chat-completions endpoint. It decides what
// to do from the person's last message: read a region's revenue and answer
// with it, read a region the person cannot see, or invent a figure. It keeps
// every request so a test can see what the AI was sent.
type scriptedAI struct {
	gridID, geoDim, revenue string
	prodDim, periodDim      string
	mu                      sync.Mutex
	requests                []map[string]any
	// finding is an investigation's finding's title ("" = the usual one).
	finding string
	// searches is what an investigation offered research plans.
	searches []map[string]string
}

func (s *scriptedAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	system := ""
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &req)
	var whole map[string]any
	_ = json.Unmarshal(raw, &whole)
	s.mu.Lock()
	s.requests = append(s.requests, whole)
	s.mu.Unlock()

	question, lastTool := "", ""
	sawTool := false
	var toolMsgs []string
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			// The date the AI Advisor adds to every question (after it, so
			// the instructions before stay the same) is no part of it here.
			q := m.Content
			if i := strings.LastIndex(q, "\n\n(Today is "); i >= 0 {
				q = q[:i]
			}
			question, sawTool, lastTool, toolMsgs = q, false, "", nil
		case "tool":
			sawTool, lastTool = true, m.Content
			toolMsgs = append(toolMsgs, m.Content)
		case "system":
			system = m.Content
		}
	}
	region := "EMEA"
	if strings.Contains(question, "AMER") {
		region = "AMER"
	}
	reply := map[string]any{"role": "assistant"}
	if strings.HasPrefix(question, "Investigation") && toolOffered(whole, "research") {
		s.researchReply(reply, toolMsgs)
	} else if strings.HasPrefix(question, "Investigation") {
		var kept struct {
			InsightID string `json:"insight_id"`
		}
		_ = json.Unmarshal([]byte(lastTool), &kept)
		s.mu.Lock()
		title := s.finding
		s.mu.Unlock()
		if title == "" {
			title = "Revenue moved in the United Kingdom"
		}
		if lastTool == "" {
			args, _ := json.Marshal(map[string]any{"kind": "risk", "title": title, "implication": "Check the UK plan.", "body": "A plan value changed.",
				"metric_ids": []string{s.revenue}, "members": map[string][]string{s.geoDim: {"UK"}}})
			reply["tool_calls"] = []map[string]any{{"id": "call_v", "type": "function", "function": map[string]any{"name": "record_insight", "arguments": string(args)}}}
		} else if kept.InsightID != "" && toolOffered(whole, "notify") {
			args, _ := json.Marshal(map[string]any{"insight_id": kept.InsightID, "summary": "Revenue changed in the United Kingdom.", "action": "Check the plan."})
			reply["tool_calls"] = []map[string]any{{"id": "call_n", "type": "function", "function": map[string]any{"name": "notify", "arguments": string(args)}}}
		} else {
			reply["content"] = "Kept one finding."
		}
	} else if strings.HasPrefix(question, "Draft the business description") {
		if lastTool == "" {
			reply["tool_calls"] = []map[string]any{{"id": "call_d", "type": "function", "function": map[string]any{"name": "list_grids", "arguments": "{}"}}}
		} else {
			reply["content"] = "Plans sales by region and product, from the plan and the actuals people enter."
		}
	} else if strings.HasPrefix(question, "Save the forecast") {
		s.saveForecastReply(reply, question, system, sawTool, lastTool)
	} else if strings.HasPrefix(question, "Optimise the plan") || strings.HasPrefix(question, "Save the optimisation") {
		s.optimiseReply(reply, question, system, sawTool, lastTool)
	} else if strings.Contains(question, "result of the approved") {
		if !sawTool {
			job := ""
			if i := strings.Index(system, ", job "); i >= 0 {
				job = strings.Fields(system[i+6:])[0]
			}
			args, _ := json.Marshal(map[string]any{"job_id": job})
			reply["tool_calls"] = []map[string]any{{"id": "call_r", "type": "function", "function": map[string]any{"name": "forecast_result", "arguments": string(args)}}}
		} else {
			s.forecastReply(reply, question, sawTool, lastTool)
		}
	} else if strings.Contains(question, "forecast") {
		s.forecastReply(reply, question, sawTool, lastTool)
	} else if strings.HasPrefix(question, "Scenario") {
		if lastTool == "" {
			args, _ := json.Marshal(map[string]any{"dimension_id": s.prodDim, "label": "Advisor case", "code": "ADV_CASE", "parent_code": "HARDWARE"})
			reply["tool_calls"] = []map[string]any{{"id": "call_s", "type": "function", "function": map[string]any{"name": "create_scenario", "arguments": string(args)}}}
		} else if strings.Contains(lastTool, `"error"`) {
			reply["content"] = "Not added."
		} else {
			reply["content"] = "Added."
		}
	} else if strings.HasPrefix(question, "Insight") {
		s.insightReply(reply, question, lastTool)
	} else if strings.HasPrefix(question, "Suggest") {
		if lastTool == "" {
			args, _ := json.Marshal(map[string]any{"text": "Give net revenue, after discounts.", "why": "Twice you said you plan in net revenue."})
			reply["tool_calls"] = []map[string]any{{"id": "call_p", "type": "function", "function": map[string]any{"name": "suggest_preference", "arguments": string(args)}}}
		} else if strings.Contains(lastTool, `"suggested":true`) {
			reply["content"] = "Suggested."
		} else {
			reply["content"] = "Not suggested."
		}
	} else if strings.HasPrefix(question, "Propose") || strings.HasPrefix(question, "Recommend") {
		s.proposeReply(reply, question, sawTool, lastTool)
	} else if strings.HasPrefix(question, "By name") {
		s.byNameReply(reply, toolMsgs)
	} else {
		s.readReply(reply, question, sawTool, lastTool, region)
	}
	finish := "stop"
	if _, ok := reply["tool_calls"]; ok {
		finish = "tool_calls"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "object": "chat.completion", "model": "test-model",
		"choices": []map[string]any{{"index": 0, "message": reply, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
}

// researchReply plans its searches, tries to search again once it has read
// them, keeps a finding from the first one's source with an outside name it is
// not sure of, and ends.
func (s *scriptedAI) researchReply(reply map[string]any, tools []string) {
	call := func(name string, args any) {
		raw, _ := json.Marshal(args)
		reply["tool_calls"] = []map[string]any{{"id": fmt.Sprintf("call_%d", len(tools)), "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}}
	}
	s.mu.Lock()
	searches := s.searches
	s.mu.Unlock()
	switch {
	case len(tools) == 0:
		call("research", map[string]any{"searches": searches})
	case strings.Contains(tools[0], `"error"`):
		reply["content"] = "Research failed."
	case len(tools) == 1:
		call("research", map[string]any{"searches": searches})
	case len(tools) == 2:
		var got struct {
			Findings []struct {
				Source string `json:"source"`
			} `json:"findings"`
		}
		_ = json.Unmarshal([]byte(tools[0]), &got)
		call("record_insight", map[string]any{"kind": "risk", "title": "Acme Cola cut its prices", "implication": "Check the laptop plan.", "body": "A competitor's price cut may slow sales.",
			"metric_ids": []string{s.revenue}, "members": map[string][]string{s.geoDim: {"UK"}, s.prodDim: {"LAPTOP"}},
			"sources": []string{got.Findings[0].Source}, "mapping": map[string]any{"external": "Acme Cola", "sure": false, "members": map[string][]string{s.prodDim: {"LAPTOP"}}}})
	default:
		reply["content"] = "Kept one finding from the web."
	}
}

// toolOffered says whether the request offers the tool named.
func toolOffered(req map[string]any, name string) bool {
	tools, _ := req["tools"].([]any)
	for _, t := range tools {
		if fn, _ := t.(map[string]any)["function"].(map[string]any); fn != nil && fn["name"] == name {
			return true
		}
	}
	return false
}

// forecastReply asks for a forecast, then gives its first period, says
// forecasting is down, or (asked to) invents one anyway.
func (s *scriptedAI) forecastReply(reply map[string]any, question string, sawTool bool, lastTool string) {
	switch {
	case strings.Contains(question, "these figures are in no result") || (sawTool && strings.Contains(question, "anyway")):
		reply["content"] = "The forecast is 1,234,567 units."
	case !sawTool:
		args, _ := json.Marshal(map[string]any{"grid_id": s.gridID, "metric_id": s.revenue, "horizon": 2})
		reply["tool_calls"] = []map[string]any{{"id": "call_f", "type": "function",
			"function": map[string]any{"name": "run_forecast", "arguments": string(args)}}}
	case strings.Contains(lastTool, `"error"`):
		reply["content"] = "Forecasting is not running on this server, so I have no forecast to give."
	case strings.Contains(lastTool, "proposal_id"):
		reply["content"] = "Approve the run below."
	default:
		var out struct {
			Periods []struct {
				Period   string  `json:"period"`
				Forecast float64 `json:"forecast"`
				Baseline float64 `json:"baseline"`
			} `json:"periods"`
		}
		_ = json.Unmarshal([]byte(lastTool), &out)
		p := out.Periods[0]
		reply["content"] = fmt.Sprintf("For %s the forecast is %s, against %s from the seasonal baseline.", p.Period, withCommas(p.Forecast), withCommas(p.Baseline))
	}
}

// readReply reads a region's revenue and gives it, says it cannot see it, or
// invents a figure.
func (s *scriptedAI) readReply(reply map[string]any, question string, sawTool bool, lastTool, region string) {
	switch {
	case strings.Contains(question, "invent"):
		reply["content"] = "Revenue in EMEA will be 987,654 next year."
	case strings.Contains(question, "these figures are in no result"):
		reply["content"] = "Revenue in EMEA will be 987,654 next year, I am sure."
	case !sawTool:
		args, _ := json.Marshal(map[string]any{"grid_id": s.gridID, "metric_ids": []string{s.revenue},
			"filters": map[string]string{s.geoDim: region}})
		reply["tool_calls"] = []map[string]any{{"id": "call_1", "type": "function",
			"function": map[string]any{"name": "query_grid", "arguments": string(args)}}}
	case strings.Contains(lastTool, `"error"`):
		reply["content"] = "I cannot see " + region + ": it is not visible to you."
	default:
		v := firstValue(json.RawMessage(lastTool))
		reply["content"] = fmt.Sprintf("Revenue in %s is %s.", region, withCommas(v))
	}
}

// saveForecastReply saves the forecast whose job id ends the question (or,
// named by none, the conversation's forecast the turn lists) into revenue for
// laptops, in whole numbers, then says what the tool said.
func (s *scriptedAI) saveForecastReply(reply map[string]any, question, system string, sawTool bool, lastTool string) {
	if sawTool {
		var out struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		_ = json.Unmarshal([]byte(lastTool), &out)
		reply["content"] = "Save: " + firstNonEmpty(out.Status, out.Error, lastTool) + "."
		return
	}
	f := strings.Fields(question)
	job := f[len(f)-1]
	if _, err := uuid.Parse(job); err != nil {
		if m := regexp.MustCompile(`forecast of [^\n]*job ([0-9a-f-]{36})`).FindStringSubmatch(system); m != nil {
			job = m[1]
		}
	}
	args, _ := json.Marshal(map[string]any{"job_id": job, "grid_id": s.gridID, "metric_id": s.revenue,
		"members": map[string]string{s.prodDim: "LAPTOP"}, "decimals": 0, "title": "Save the revenue forecast", "reason": "As asked."})
	reply["tool_calls"] = []map[string]any{{"id": "call_sf", "type": "function", "function": map[string]any{"name": "save_forecast", "arguments": string(args)}}}
}

// optimiseReply runs the optimisation whose widget ends the question, or saves
// the conversation's optimisation the turn lists, then says what the tool said.
func (s *scriptedAI) optimiseReply(reply map[string]any, question, system string, sawTool bool, lastTool string) {
	if sawTool {
		var out struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		_ = json.Unmarshal([]byte(lastTool), &out)
		reply["content"] = "Done: " + firstNonEmpty(out.Status, out.Error, lastTool) + "."
		return
	}
	call := func(name string, args any) {
		raw, _ := json.Marshal(args)
		reply["tool_calls"] = []map[string]any{{"id": "call_o", "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}}
	}
	if strings.HasPrefix(question, "Optimise the plan") {
		f := strings.Fields(question)
		call("run_optimisation", map[string]any{"widget_id": f[len(f)-1]})
		return
	}
	job := ""
	if m := regexp.MustCompile(`optimisation[^\n]*job ([0-9a-f-]{36})`).FindStringSubmatch(system); m != nil {
		job = m[1]
	}
	call("save_optimisation", map[string]any{"job_id": job, "title": "Save the optimised targets", "reason": "As asked."})
}

// byNameReply reads revenue in EMEA naming the grid, the metric and the
// dimension where the tools want their ids, as the AI sometimes does: the
// names come from list_grids and describe_grid, read by name.
func (s *scriptedAI) byNameReply(reply map[string]any, tools []string) {
	call := func(name string, args any) {
		raw, _ := json.Marshal(args)
		reply["tool_calls"] = []map[string]any{{"id": fmt.Sprintf("call_n%d", len(tools)), "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}}
	}
	var listed struct {
		Grids []struct {
			ID, Name   string
			Dimensions []struct{ ID, Name string }
		}
	}
	gridName, geoName := "", ""
	if len(tools) > 0 {
		_ = json.Unmarshal([]byte(tools[0]), &listed)
		for _, g := range listed.Grids {
			if g.ID == s.gridID {
				gridName = g.Name
				for _, d := range g.Dimensions {
					if d.ID == s.geoDim {
						geoName = d.Name
					}
				}
			}
		}
	}
	switch len(tools) {
	case 0:
		call("list_grids", map[string]any{})
	case 1:
		call("describe_grid", map[string]any{"grid_id": gridName})
	case 2:
		var desc struct{ Metrics []struct{ ID, Name string } }
		_ = json.Unmarshal([]byte(tools[1]), &desc)
		metric := ""
		for _, m := range desc.Metrics {
			if m.ID == s.revenue {
				metric = m.Name
			}
		}
		call("query_grid", map[string]any{"grid_id": gridName, "metric_ids": []string{metric}, "filters": map[string]string{geoName: "EMEA"}})
	default:
		if strings.Contains(tools[2], `"error"`) {
			reply["content"] = "Not read: " + tools[2]
		} else {
			reply["content"] = fmt.Sprintf("Revenue in EMEA is %s.", withCommas(firstValue(json.RawMessage(tools[2]))))
		}
	}
}

// firstValue is the first number under a "value" key.
func firstValue(raw json.RawMessage) float64 {
	var v any
	_ = json.Unmarshal(raw, &v)
	// A grid read as the AI Advisor gets it: a table, its first row's first
	// metric value after its members.
	if m, ok := v.(map[string]any); ok {
		if res, ok := m["result"].(map[string]any); ok {
			m = res
		}
		if rows, ok := m["rows"].([]any); ok && len(rows) > 0 {
			if row, ok := rows[0].([]any); ok {
				metrics, _ := m["metrics"].([]any)
				at := len(row) - len(metrics)
				if cols, _ := m["columns"].([]any); len(cols) == 2 && cols[0] == "metric" {
					at = 1 // a read with no breakdown: a row per metric
				}
				if at >= 0 && at < len(row) {
					if n, ok := row[at].(float64); ok {
						return n
					}
				}
			}
		}
	}
	var find func(any) (float64, bool)
	find = func(x any) (float64, bool) {
		switch t := x.(type) {
		case map[string]any:
			if n, ok := t["value"].(float64); ok {
				return n, true
			}
			for _, c := range t {
				if n, ok := find(c); ok {
					return n, true
				}
			}
		case []any:
			for _, c := range t {
				if n, ok := find(c); ok {
					return n, true
				}
			}
		}
		return 0, false
	}
	n, _ := find(v)
	return n
}

func withCommas(v float64) string {
	s := fmt.Sprintf("%.0f", v)
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}

// advisorWorker runs the AI Advisor's loop against the workers' listener
// until ctx ends, as cmd/advisor does, with the stand-in AI.
func (d *serviceDemo) advisorWorker(ctx context.Context, ai *httptest.Server) {
	client := &http.Client{Timeout: time.Minute}
	for ctx.Err() == nil {
		status, out := d.worker("/v1/claim", testAdvisorToken, "", map[string]any{"worker_id": "adv-1", "version": "test", "wait_seconds": 1})
		if status != http.StatusOK {
			continue
		}
		job, _ := out["job"].(map[string]any)
		grant, _ := out["grant"].(string)
		aiInfo, _ := out["ai"].(map[string]any)
		if aiInfo == nil {
			d.t.Errorf("a chat turn was handed no AI: %v", out)
			continue
		}
		gw := advisor.NewHTTPGateway(d.workers.URL+"/v1", testAdvisorToken, idOf(job), grant, client)
		provider := providers.NewOpenAIAt(aiInfo["api_key"].(string), ai.URL, client)
		if err := advisor.Run(ctx, gw, provider, aiInfo["model"].(string)); err != nil && ctx.Err() == nil {
			d.t.Errorf("turn: %v", err)
		}
	}
}

// ask posts a question and waits for its answer.
func (d *serviceDemo) ask(persona, convID, text string) map[string]any {
	d.t.Helper()
	d.call("POST", "/api/advisor/conversations/"+convID+"/messages", persona, map[string]any{"text": text})
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out := d.call("GET", "/api/advisor/conversations/"+convID, persona, nil)
		msgs, _ := out["messages"].([]any)
		last, _ := msgs[len(msgs)-1].(map[string]any)
		if last["status"] != "pending" {
			return last
		}
		time.Sleep(100 * time.Millisecond)
	}
	d.t.Fatalf("no answer to %q", text)
	return nil
}

// The AI Advisor's chat (stage 7, 7a): a turn reads as the person, the
// answer's figures are checked against what it read, an invented figure holds
// the answer back, a region the person cannot see stays unseen, and the
// conversation is theirs alone.
// Requirements: CTX-04, INT-01, INT-02, MEM-01, RUN-01, SEC-01, UX-01
func TestAdvisorChat(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	d.setAccessRules(d.westRepID, member(d.geo["AMER"], "hidden"))
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"]}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID

	conv := d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID})
	convID := idOf(conv)
	// Not ready: the chat is off in the model, and the person is told why.
	if st := d.call("GET", "/api/advisor"+modelQ, d.westRep, nil); st["ready"] != false || !strings.Contains(fmt.Sprint(st["reason"]), "not turned on") {
		t.Fatalf("chat off: %v", st)
	}
	if status, raw := d.req("POST", "/api/advisor/conversations/"+convID+"/messages", d.westRep, map[string]any{"text": "hello"}); status != http.StatusServiceUnavailable {
		t.Fatalf("a message with the chat off: %d %s", status, raw)
	}
	// A business user cannot turn it on; the developer can.
	if status, _ := d.req("PUT", "/api/developer/advisor-settings"+modelQ, d.westRep, map[string]any{"chat_enabled": true}); status != http.StatusForbidden {
		t.Fatalf("a business user turned the chat on: %d", status)
	}
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	if st := d.call("GET", "/api/advisor"+modelQ, d.westRep, nil); st["ready"] != false || !strings.Contains(fmt.Sprint(st["reason"]), "No AI key") {
		t.Fatalf("no key: %v", st)
	}
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatalf("the Advisor never became ready: %v", d.call("GET", "/api/advisor"+modelQ, d.westRep, nil))
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 1. A figure read as the person: answered, with its evidence.
	ans := d.ask(d.westRep, convID, "What is revenue in EMEA?")
	if ans["status"] != "done" || !strings.Contains(fmt.Sprint(ans["content"]), "Revenue in EMEA is ") {
		t.Fatalf("answer from a read: %v", ans)
	}
	ev := d.call("GET", "/api/advisor/messages/"+idOf(ans)+"/evidence", d.westRep, nil)["evidence"].([]any)
	if len(ev) != 1 || ev[0].(map[string]any)["tool"] != "query_grid" || ev[0].(map[string]any)["result"] == nil {
		t.Fatalf("evidence: %v", ev)
	}
	// 1b. Names where ids are wanted ("Demand" for a grid's id, as the AI
	// sometimes sends): taken as the ids, since each names exactly one grid,
	// metric and dimension the person reads; the same figure, no error.
	byName := d.ask(d.westRep, convID, "By name: what is revenue in EMEA?")
	if byName["status"] != "done" || fmt.Sprint(byName["content"]) != fmt.Sprint(ans["content"]) {
		t.Fatalf("read by names: %v, by ids: %v", byName["content"], ans["content"])
	}
	for _, e := range d.call("GET", "/api/advisor/messages/"+idOf(byName)+"/evidence", d.westRep, nil)["evidence"].([]any) {
		if msg := fmt.Sprint(e.(map[string]any)["error"]); msg != "" && msg != "<nil>" {
			t.Fatalf("a read by name failed: %v", e)
		}
	}
	// The AI was sent the person's question and the model's context, never the key.
	ai.mu.Lock()
	sent, _ := json.Marshal(ai.requests)
	ai.mu.Unlock()
	if !strings.Contains(string(sent), "What is revenue in EMEA?") || strings.Contains(string(sent), "sk-test-advisor") {
		t.Fatalf("what the AI was sent: %.400s", sent)
	}

	// 2. An invented figure, kept after one correction: held back.
	held := d.ask(d.westRep, convID, "Please invent next year's revenue.")
	if held["status"] != "held_back" || strings.Contains(fmt.Sprint(held["content"]), "987") {
		t.Fatalf("an invented figure: %v", held)
	}
	var keptText string
	if err := d.pool.QueryRow(context.Background(), `SELECT COALESCE(held_text, '') FROM service.advisor_message WHERE id = $1::uuid`, idOf(held)).Scan(&keptText); err != nil || !strings.Contains(keptText, "987,654") {
		t.Fatalf("the held-back text is kept for the record: %q %v", keptText, err)
	}

	// 3. A region the person cannot see: the read is refused, no figure given.
	hidden := d.ask(d.westRep, convID, "And revenue in AMER?")
	if hidden["status"] != "done" || !strings.Contains(fmt.Sprint(hidden["content"]), "cannot see AMER") {
		t.Fatalf("a hidden region: %v", hidden)
	}
	ev = d.call("GET", "/api/advisor/messages/"+idOf(hidden)+"/evidence", d.westRep, nil)["evidence"].([]any)
	if len(ev) != 1 || ev[0].(map[string]any)["error"] == "" || ev[0].(map[string]any)["result"] != nil {
		t.Fatalf("the hidden region's read: %v", ev)
	}

	// Searched: the conversations whose title or messages hold the text, with
	// where; another's never.
	found := d.call("GET", "/api/advisor"+modelQ+"&q=emea", d.westRep, nil)["conversations"].([]any)
	if len(found) != 1 || !strings.Contains(fmt.Sprint(found[0].(map[string]any)["match"]), "EMEA") {
		t.Fatalf("searched for emea: %v", found)
	}
	if got := matchExcerpt("### Sales\n\nThe **Notes for Germany** say that `Edeka` moves its promotions.", "edeka"); got != "Sales The Notes for Germany say that Edeka moves its promotions." {
		t.Fatalf("an excerpt: %q", got)
	}
	if none := d.call("GET", "/api/advisor"+modelQ+"&q=zz%25_no_such", d.westRep, nil)["conversations"].([]any); len(none) != 0 {
		t.Fatalf("searched for nothing there: %v", none)
	}
	if theirs := d.call("GET", "/api/advisor"+modelQ+"&q=emea", d.eastRep, nil)["conversations"].([]any); len(theirs) != 0 {
		t.Fatalf("another person found the conversation: %v", theirs)
	}
	// The conversation and its evidence are the person's alone.
	if status, _ := d.req("GET", "/api/advisor/conversations/"+convID, d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("another person opened the conversation: %d", status)
	}
	if status, _ := d.req("GET", "/api/advisor/messages/"+idOf(ans)+"/evidence", d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("another person read the evidence: %d", status)
	}

	// Memory: the person adds, corrects, stops and removes their own.
	mem := d.call("POST", "/api/advisor/memory", d.westRep, map[string]any{"model_id": d.modelID, "kind": "objective", "text": "Grow EMEA margin"})
	items := mem["memory"].([]any)
	if len(items) != 1 {
		t.Fatalf("memory: %v", mem)
	}
	itemID := idOf(items[0].(map[string]any))
	if status, _ := d.req("PATCH", "/api/advisor/memory/"+itemID, d.eastRep, map[string]any{"text": "x"}); status != http.StatusNotFound {
		t.Fatalf("another person changed the memory: %d", status)
	}
	d.call("PATCH", "/api/advisor/memory/"+itemID, d.westRep, map[string]any{"state": "stopped"})
	d.call("DELETE", "/api/advisor/memory/"+itemID, d.westRep, nil)

	// Each AI call was taken from the limits: two in each of the three turns,
	// and four in the one read by names.
	var calls int
	if err := d.pool.QueryRow(context.Background(), `SELECT COALESCE(sum(calls), 0) FROM service.advisor_usage WHERE application_id = $1::uuid`, d.appID).Scan(&calls); err != nil || calls != 10 {
		t.Fatalf("AI calls counted: %d %v", calls, err)
	}

	// Deleting the conversation deletes its messages and evidence.
	d.call("DELETE", "/api/advisor/conversations/"+convID, d.westRep, nil)
	var left int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.advisor_evidence WHERE conversation_id = $1::uuid`, convID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("evidence left after delete: %d %v", left, err)
	}
}

// fakeForecaster finishes every forecast job it is given with a fixed result
// of two periods, as a Forecasting Engine would.
func (d *serviceDemo) fakeForecaster(ctx context.Context) {
	d.fakeForecasterWith(ctx, map[string]any{"kind": "forecast", "status": "ok",
		"metric": map[string]any{"name": "revenue", "label": "Revenue"},
		"time":   map[string]any{"name": "period", "history_from": "Q1", "cutoff": "Q4", "periods": []map[string]any{{"code": "Q1-27"}, {"code": "Q2-27"}}},
		"series": []map[string]any{
			{"key": map[string]string{"geo": "UK"}, "selected": "auto_ets", "forecasts": map[string]any{
				"auto_ets": map[string]any{"mean": []float64{410000, 420000}}, "seasonal_naive": map[string]any{"mean": []float64{400000, 400000}}}},
			{"key": map[string]string{"geo": "DE"}, "selected": "auto_ets", "forecasts": map[string]any{
				"auto_ets": map[string]any{"mean": []float64{310500, 320000}}, "seasonal_naive": map[string]any{"mean": []float64{300000, 300000}}}},
		},
		"backtest": map[string]any{"windows": 3, "baseline": "seasonal_naive", "best_overall": "auto_ets",
			"overall":  map[string]any{"auto_ets": map[string]any{"wape": 0.0812}, "seasonal_naive": map[string]any{"wape": 0.1433}},
			"selected": map[string]any{"auto_ets": 2}},
		"methods": []map[string]any{{"id": "auto_ets", "name": "AutoETS"}, {"id": "seasonal_naive", "name": "Seasonal naive"}},
	})
}

// fakeForecasterWith finishes every forecast job it is given with result.
func (d *serviceDemo) fakeForecasterWith(ctx context.Context, result map[string]any) {
	for ctx.Err() == nil {
		status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "fc-1", "version": "test", "wait_seconds": 1})
		if status != http.StatusOK {
			continue
		}
		job, _ := out["job"].(map[string]any)
		d.worker("/v1/jobs/"+idOf(job)+"/finish", testForecastingToken, out["grant"].(string), map[string]any{"status": "succeeded", "result": result})
	}
}

// The AI Advisor's forecasts (7b): with forecasting stopped it says so and
// gives no number (a number it makes up anyway is held back); with an engine
// running, the forecast's figures are evidence like any read.
// Requirements: AUT-02, DEP-02, INT-02
func TestAdvisorForecast(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"]}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))

	// No forecasting worker: the tool says so, the answer has no figure.
	down := d.ask(d.westRep, conv, "What is the revenue forecast for next quarter?")
	if down["status"] != "done" || !strings.Contains(fmt.Sprint(down["content"]), "not running") {
		t.Fatalf("forecasting stopped: %v", down)
	}
	ev := d.call("GET", "/api/advisor/messages/"+idOf(down)+"/evidence", d.westRep, nil)["evidence"].([]any)
	if len(ev) != 1 || !strings.Contains(fmt.Sprint(ev[0].(map[string]any)["error"]), "not running") {
		t.Fatalf("forecasting stopped, evidence: %v", ev)
	}
	// Asked for a number anyway, the made-up forecast is held back.
	invented := d.ask(d.westRep, conv, "Give me a forecast anyway, any number.")
	if invented["status"] != "held_back" {
		t.Fatalf("a made-up forecast: %v", invented)
	}

	// A forecasting worker: the forecast's totals and baseline are evidence.
	go d.fakeForecaster(ctx)
	deadline = time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/services/status", d.dev, nil)["forecasting"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the fake forecaster never ran")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ans := d.ask(d.westRep, conv, "Now the revenue forecast for next quarter?")
	if ans["status"] != "done" || !strings.Contains(fmt.Sprint(ans["content"]), "720,500") || !strings.Contains(fmt.Sprint(ans["content"]), "700,000") {
		t.Fatalf("a forecast: %v", ans)
	}
	ev = d.call("GET", "/api/advisor/messages/"+idOf(ans)+"/evidence", d.westRep, nil)["evidence"].([]any)
	if len(ev) != 1 || ev[0].(map[string]any)["tool"] != "run_forecast" || ev[0].(map[string]any)["result"] == nil {
		t.Fatalf("a forecast, evidence: %v", ev)
	}
	var trigger, requester string
	if err := d.pool.QueryRow(context.Background(), `SELECT trigger_type, requested_by::text FROM service.job WHERE service = 'forecasting' ORDER BY created_at DESC LIMIT 1`).Scan(&trigger, &requester); err != nil ||
		trigger != "advisor" || requester != d.westRepID {
		t.Fatalf("the forecast job: %q %q %v", trigger, requester, err)
	}
}

// The AI Advisor saves a forecast it ran into an input metric (owner,
// 2027-01-01: "give ability to AI advisor to save data"): the engine's own
// values, mapped onto the destination's cells, as a proposal the policy
// decides; approved, they are written as the person. A forecast this
// conversation did not run or read is not saved.
// Requirements: AUT-02, PLN-03
func TestAdvisorSaveForecast(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	go d.fakeForecasterWith(ctx, map[string]any{"kind": "forecast", "status": "ok",
		"metric": map[string]any{"name": "revenue", "label": "Revenue"},
		"time":   map[string]any{"name": "period", "dimension_id": d.periodDim, "cutoff": "Q2", "periods": []map[string]any{{"code": "Q3"}, {"code": "Q4"}}},
		"series": []map[string]any{
			{"key": map[string]string{d.geoDim: "UK"}, "selected": "auto_ets", "forecasts": map[string]any{
				"auto_ets": map[string]any{"mean": []float64{410000.4, 420000.6}}, "seasonal_naive": map[string]any{"mean": []float64{400000, 400000}}}},
			{"key": map[string]string{d.geoDim: "DE"}, "selected": "seasonal_naive", "forecasts": map[string]any{
				"auto_ets": map[string]any{"mean": []float64{310500, 320000}}, "seasonal_naive": map[string]any{"mean": []float64{300000, 300000}}}},
		},
		"backtest": map[string]any{"windows": 3, "baseline": "seasonal_naive", "best_overall": "auto_ets",
			"overall": map[string]any{"auto_ets": map[string]any{"wape": 0.0812}, "seasonal_naive": map[string]any{"wape": 0.1433}}},
		"methods": []map[string]any{{"id": "auto_ets", "name": "AutoETS"}, {"id": "seasonal_naive", "name": "Seasonal naive"}},
	})
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true ||
		d.call("GET", "/api/services/status", d.dev, nil)["forecasting"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor or the fake forecaster never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	if ans := d.ask(d.westRep, conv, "The revenue forecast for the next two quarters?"); ans["status"] != "done" {
		t.Fatalf("the forecast: %v", ans)
	}
	var jobID string
	if err := d.pool.QueryRow(context.Background(), `SELECT id::text FROM service.job WHERE service = 'forecasting' ORDER BY created_at DESC LIMIT 1`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	// A forecast this conversation never ran or read: not saved.
	if ans := d.ask(d.westRep, conv, "Save the forecast "+uuid.NewString()); !strings.Contains(fmt.Sprint(ans["content"]), "not_found") {
		t.Fatalf("an unknown forecast saved: %v", ans["content"])
	}
	// Its own forecast, asked for in a later turn without its id (the turn
	// lists the conversation's runs): each combination's chosen values become
	// the cells, rounded to whole numbers as asked, waiting for approval.
	ans := d.ask(d.westRep, conv, "Save the forecast.")
	if !strings.Contains(fmt.Sprint(ans["content"]), "proposed") {
		t.Fatalf("the save: %v", ans["content"])
	}
	p := d.lastProposal(d.westRep, conv)
	want := map[string]float64{"UK/Q3": 410000, "UK/Q4": 420001, "DE/Q3": 300000, "DE/Q4": 300000}
	cells := p["cells"].([]any)
	if len(cells) != len(want) {
		t.Fatalf("cells: %v", cells)
	}
	blank := 0
	for _, c := range cells {
		if c.(map[string]any)["before"] == nil {
			blank++
		}
	}
	if blank == 0 {
		t.Fatalf("no cell was blank before, so blank cells' names are not tested: %v", cells)
	}
	for _, c := range cells {
		cm := c.(map[string]any)
		m := cm["members"].(map[string]any)
		k := fmt.Sprint(m[d.geoDim], "/", m[d.periodDim])
		if m[d.prodDim] != "LAPTOP" || cm["after"] != want[k] {
			t.Fatalf("cell %s: %v", k, cm)
		}
		// named for people, blank cells too: "Laptop", not "LAPTOP"
		if label := fmt.Sprint(cm["label"]); !strings.Contains(label, "Laptop") || strings.Contains(label, "LAPTOP") {
			t.Fatalf("cell %s is labelled %q", k, label)
		}
	}
	if !strings.Contains(fmt.Sprint(p["assumptions"]), jobID) {
		t.Fatalf("the proposal does not name its forecast: %v", p["assumptions"])
	}
	// Its cells as a file (owner, 2027-01-01): CSV or Excel, a column per
	// dimension with names and codes, now, proposed and the change; the
	// proposal's owner alone downloads it.
	status, raw := d.req("GET", "/api/advisor/proposals/"+idOf(p)+"/cells?format=csv", d.westRep, nil)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if status != http.StatusOK || len(lines) != 1+len(want) || !strings.HasPrefix(lines[0], "Metric,") || !strings.HasSuffix(strings.TrimSpace(lines[0]), "Now,Proposed,Change") ||
		!strings.Contains(string(raw), "Laptop") || !strings.Contains(string(raw), "LAPTOP") || !strings.Contains(string(raw), "420001") {
		t.Fatalf("the CSV: %d %s", status, raw)
	}
	if status, raw := d.req("GET", "/api/advisor/proposals/"+idOf(p)+"/cells?format=xlsx", d.westRep, nil); status != http.StatusOK || !strings.HasPrefix(string(raw), "PK") {
		t.Fatalf("the Excel file: %d %.40q", status, raw)
	}
	if status, _ := d.req("GET", "/api/advisor/proposals/"+idOf(p)+"/cells?format=csv", d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("another person downloaded the cells: %d", status)
	}
	// Approved: written as the person.
	if out := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil); out["status"] != "applied" {
		t.Fatalf("approved: %v", out)
	}
	for k, v := range want {
		geo, period, _ := strings.Cut(k, "/")
		if got := d.inputValue("revenue", geo, "LAPTOP", period); got != v {
			t.Fatalf("%s saved as %v, want %v", k, got, v)
		}
	}
}

// The AI Advisor saves an optimisation's plan (owner, 2027-01-01, with the
// forecast save): the solver's own values into the decisions' cells, as a
// proposal the policy decides, asked for in a later turn without the run's
// id; approved, written as the person.
// Requirements: AUT-02, PLN-03
func TestAdvisorSaveOptimisation(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	// An engine with a solver, then the developer's Optimisation widget.
	catalogue := map[string]any{"engine": map[string]any{"version": "test"}, "methods": []any{}, "reconciliation": []any{},
		"optimisation": []map[string]any{{"id": "highs", "name": "HiGHS", "category": "optimisation", "version": "highspy==test+adapter.1"}}}
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-cat", "version": "test", "wait_seconds": 0, "catalogue": catalogue}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	def := map[string]any{
		"filters":   map[string][]string{d.geoDim: {"EMEA"}, d.periodDim: {"Q3", "Q4"}},
		"decision":  map[string]any{"metric_id": d.metric["target"], "lower": map[string]any{"value": 0}, "upper": map[string]any{"value": 100}},
		"objective": map[string]any{"sense": "maximise", "coefficient": map[string]any{"metric_id": d.metric["revenue"]}},
		"limits":    []map[string]any{{"label": "Per quarter", "group_by": []string{d.periodDim}, "op": "<=", "bound": map[string]any{"value": 150}}},
		"solver":    "highs", "time_limit_seconds": 10, "blank": "zero",
	}
	dashID := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Plan", "revision_id": d.revID}))
	status, created := d.widgetReq("POST", "/api/developer/dashboards/"+dashID+"/widgets", d.dev, map[string]any{"widget_type": "optimisation",
		"ref_id": d.gridID, "widget_props": map[string]any{"optimisation": map[string]any{"definition": def, "filter_dimension_ids": []string{d.geoDim}}},
		"pos_x": 0, "pos_y": 0, "size_w": 800, "size_h": 500})
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("widget: %d %v", status, created)
	}
	cells := []map[string]any{}
	for _, geo := range []string{"UK", "DE"} {
		for _, prod := range []string{"LAPTOP", "MONITOR"} {
			for _, q := range []string{"Q3", "Q4"} {
				cells = append(cells, map[string]any{"key": map[string]string{d.geoDim: geo, d.prodDim: prod}, "period": q, "before": nil, "after": 37.5})
			}
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	go d.fakeForecasterWith(ctx, map[string]any{"kind": "optimise", "status": "optimal", "status_text": "The best plan there is.",
		"decisions": map[string]any{"metric_id": d.metric["target"], "cells": cells}, "objective": map[string]any{"value": 1234.5},
		"solver": map[string]any{"id": "highs", "version": "highspy==test+adapter.1"}, "time": map[string]any{"dimension_id": d.periodDim},
		"provenance": map[string]any{"read_etag": "x", "engine_version": "test"}})
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	if ans := d.ask(d.westRep, conv, "Optimise the plan "+idOf(created)); !strings.Contains(fmt.Sprint(ans["content"]), "optimal") {
		t.Fatalf("the optimisation: %v", ans["content"])
	}
	ans := d.ask(d.westRep, conv, "Save the optimisation.")
	if !strings.Contains(fmt.Sprint(ans["content"]), "proposed") {
		t.Fatalf("the save: %v", ans["content"])
	}
	p := d.lastProposal(d.westRep, conv)
	got := p["cells"].([]any)
	if len(got) != len(cells) {
		t.Fatalf("cells: %d, want %d: %v", len(got), len(cells), got)
	}
	for _, c := range got {
		cm := c.(map[string]any)
		if cm["metric_id"] != d.metric["target"] || cm["after"] != 37.5 {
			t.Fatalf("a cell: %v", cm)
		}
	}
	if out := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil); out["status"] != "applied" {
		t.Fatalf("approved: %v", out)
	}
	if v := d.inputValue("target", "DE", "MONITOR", "Q4"); v != 37.5 {
		t.Fatalf("DE monitors Q4 saved as %v", v)
	}
}

// proposeReply proposes the number in the question for revenue of UK, Laptop,
// Q1 (or recommends an action), then reports what the tool said.
func (s *scriptedAI) proposeReply(reply map[string]any, question string, sawTool bool, lastTool string) {
	if sawTool {
		var out struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		_ = json.Unmarshal([]byte(lastTool), &out)
		reply["content"] = "Proposal: " + firstNonEmpty(out.Status, "refused") + "."
		return
	}
	if strings.HasPrefix(question, "Recommend a promotion") {
		args, _ := json.Marshal(map[string]any{"title": "Run a promotion", "reason": "A competitor launched.",
			"effect": "Lifts sales by 37%.", "assumptions": []string{"Past promotions lifted sales by 37%"}})
		reply["tool_calls"] = []map[string]any{{"id": "call_a", "type": "function", "function": map[string]any{"name": "propose_action", "arguments": string(args)}}}
		return
	}
	if strings.HasPrefix(question, "Recommend") {
		args, _ := json.Marshal(map[string]any{"title": "Check recent orders", "reason": "A competitor launched.",
			"assumptions": []string{"Orders follow the launch"},
			"links":       []map[string]any{{"grid_id": s.gridID, "metric_id": s.revenue}}})
		reply["tool_calls"] = []map[string]any{{"id": "call_a", "type": "function", "function": map[string]any{"name": "propose_action", "arguments": string(args)}}}
		return
	}
	value := 7777777.0 // a value from nowhere, unless the question names one
	for _, w := range strings.Fields(question) {
		if v, err := strconv.ParseFloat(w, 64); err == nil {
			value = v
		}
	}
	args, _ := json.Marshal(map[string]any{"title": "Raise UK laptops", "reason": "As asked.", "assumptions": []string{"none"},
		"cells": []map[string]any{{"grid_id": s.gridID, "metric_id": s.revenue,
			"members": map[string]string{s.geoDim: "UK", s.prodDim: "LAPTOP", s.periodDim: "Q1"}, "value": value}}})
	reply["tool_calls"] = []map[string]any{{"id": "call_p", "type": "function", "function": map[string]any{"name": "propose_values", "arguments": string(args)}}}
}

// inputValue is an input cell's stored value.
func (d *serviceDemo) inputValue(metric, geo, prod, period string) float64 {
	d.t.Helper()
	dims, _ := json.Marshal(map[string]string{d.geoDim: geo, d.prodDim: prod, d.periodDim: period})
	var v float64
	if err := d.pool.QueryRow(context.Background(), `SELECT value FROM runtime.fact_input WHERE metric_id = $1::uuid AND dim_members = $2::jsonb
		AND source_ref IS NULL AND revision_id = (SELECT active_revision_id FROM core.model WHERE id = $3::uuid) ORDER BY entered_at DESC LIMIT 1`,
		d.metric[metric], dims, d.modelID).Scan(&v); err != nil {
		var sample string
		_ = d.pool.QueryRow(context.Background(), `SELECT dim_members::text FROM runtime.fact_input WHERE metric_id = $1::uuid LIMIT 1`, d.metric[metric]).Scan(&sample)
		d.t.Fatalf("read %s %s/%s/%s: %v (looked for %s; a row has %s)", metric, geo, prod, period, err, dims, sample)
	}
	return v
}

// lastProposal is the proposals of the conversation's last answer.
func (d *serviceDemo) lastProposal(persona, convID string) map[string]any {
	d.t.Helper()
	msgs := d.call("GET", "/api/advisor/conversations/"+convID, persona, nil)["messages"].([]any)
	props, _ := msgs[len(msgs)-1].(map[string]any)["proposals"].([]any)
	if len(props) != 1 {
		d.t.Fatalf("the last answer's proposals: %v", props)
	}
	return props[0].(map[string]any)
}

// The AI Advisor's proposals (7c): with approval by default, an approval
// checked again and written once as the person; approving again changes
// nothing; undoing proposes the values before; a cell that moved makes it
// stale; a value from nowhere is refused; the policy's automatic and off are
// kept; nobody else sees or approves it; a recommendation changes nothing.
// Requirements: ACT-03, ACT-04, AUT-03, PLN-03, PLN-04, PLN-05
func TestAdvisorProposals(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	before := d.inputValue("revenue", "UK", "LAPTOP", "Q1")

	// Official data, with approval by default: proposed, nothing written.
	if a := d.ask(d.westRep, conv, "Propose 123456 for UK laptops"); a["content"] != "Proposal: proposed." {
		ev := d.call("GET", "/api/advisor/messages/"+idOf(a)+"/evidence", d.westRep, nil)
		t.Fatalf("proposed: %v\nevidence: %v", a, ev)
	}
	p := d.lastProposal(d.westRep, conv)
	cell := p["cells"].([]any)[0].(map[string]any)
	if p["status"] != "proposed" || p["action"] != "modify_official_data" || cell["before"] != before || cell["after"] != 123456.0 || !strings.Contains(fmt.Sprint(cell["label"]), "United Kingdom") {
		t.Fatalf("the proposal: %v", p)
	}
	if v := d.inputValue("revenue", "UK", "LAPTOP", "Q1"); v != before {
		t.Fatalf("written before approval: %v", v)
	}
	// Nobody else sees or approves it.
	if status, _ := d.req("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("another person approved it: %d", status)
	}
	// Approved: checked again and written as the person, once.
	out := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil)
	if out["status"] != "applied" || d.inputValue("revenue", "UK", "LAPTOP", "Q1") != 123456 {
		t.Fatalf("approved: %v", out)
	}
	if out := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil); out["status"] != "applied" || !strings.Contains(fmt.Sprint(out["note"]), "already") {
		t.Fatalf("approved again: %v", out)
	}
	var audits int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit.audit_event WHERE event_type = 'advisor_proposal.decided' AND resource_id = $1`, idOf(p)).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit events: %d %v", audits, err)
	}
	// Undo: the values before, proposed back, approved.
	undo := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/reverse", d.westRep, nil)["proposal"].(map[string]any)
	_ = undo
	var undoID string
	if err := d.pool.QueryRow(context.Background(), `SELECT id::text FROM service.advisor_proposal WHERE title LIKE 'Undo:%' AND user_id = $1::uuid`, d.westRepID).Scan(&undoID); err != nil {
		t.Fatal(err)
	}
	if out := d.call("POST", "/api/advisor/proposals/"+undoID+"/approve", d.westRep, nil); out["status"] != "applied" || d.inputValue("revenue", "UK", "LAPTOP", "Q1") != before {
		t.Fatalf("undone: %v", out)
	}

	// A cell that moved since it was proposed: stale, nothing written.
	d.ask(d.westRep, conv, "Propose 222222 for UK laptops")
	stale := d.lastProposal(d.westRep, conv)
	if status, body := d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 999); status != http.StatusOK {
		t.Fatalf("write: %d %s", status, body)
	}
	if out := d.call("POST", "/api/advisor/proposals/"+idOf(stale)+"/approve", d.westRep, nil); out["status"] != "stale" || d.inputValue("revenue", "UK", "LAPTOP", "Q1") != 999 {
		t.Fatalf("a moved cell: %v", out)
	}

	// A value no result holds: refused by the tool.
	ai.mu.Lock()
	ai.requests = nil
	ai.mu.Unlock()
	if a := d.ask(d.westRep, conv, "Propose a change to UK laptops"); a["content"] != "Proposal: refused." {
		t.Fatalf("a value from nowhere: %v", a)
	}

	// Automatic for every role: applied at once. Off: refused.
	d.call("PUT", "/api/developer/action-policy"+modelQ, d.dev, map[string]any{"action": "modify_official_data", "mode": "automatic"})
	if a := d.ask(d.westRep, conv, "Propose 333333 for UK laptops"); a["content"] != "Proposal: applied." || d.inputValue("revenue", "UK", "LAPTOP", "Q1") != 333333 {
		t.Fatalf("automatic: %v", a)
	}
	d.call("PUT", "/api/developer/action-policy"+modelQ, d.dev, map[string]any{"action": "modify_official_data", "mode": "off"})
	if a := d.ask(d.westRep, conv, "Propose 444444 for UK laptops"); a["content"] != "Proposal: refused." || d.inputValue("revenue", "UK", "LAPTOP", "Q1") != 333333 {
		t.Fatalf("off: %v", a)
	}

	// A recommendation's figures are checked: an uplift read nowhere is refused.
	if a := d.ask(d.westRep, conv, "Recommend a promotion"); a["content"] != "Proposal: refused." {
		t.Fatalf("a recommendation with an invented uplift: %v", a)
	}
	// A recommendation changes nothing, keeps what it rests on, and the
	// person marks it done.
	d.ask(d.westRep, conv, "Recommend what to check")
	rec := d.lastProposal(d.westRep, conv)
	if rec["kind"] != "action" || rec["status"] != "proposed" || fmt.Sprint(rec["assumptions"]) != "[Orders follow the launch]" {
		t.Fatalf("a recommendation: %v", rec)
	}
	if out := d.call("POST", "/api/advisor/proposals/"+idOf(rec)+"/done", d.westRep, nil); out["status"] != "applied" {
		t.Fatalf("marked done: %v", out)
	}
	list := d.call("GET", "/api/advisor/proposals"+modelQ, d.westRep, nil)["proposals"].([]any)
	if len(list) != 5 { // the first, its undo, the stale one, the automatic one, the recommendation
		t.Fatalf("the person's proposals: %d", len(list))
	}
	if other := d.call("GET", "/api/advisor/proposals"+modelQ, d.eastRep, nil)["proposals"].([]any); len(other) != 0 {
		t.Fatalf("another person's list: %v", other)
	}
}

// insightReply reads EMEA's revenue, keeps it as an insight (or one with a
// made-up figure), then says what happened.
func (s *scriptedAI) insightReply(reply map[string]any, question, lastTool string) {
	call := func(name string, args any) {
		raw, _ := json.Marshal(args)
		reply["tool_calls"] = []map[string]any{{"id": "call_i", "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}}
	}
	switch {
	case lastTool == "" && strings.Contains(question, "Americas"):
		call("record_insight", map[string]any{"kind": "fact", "title": "Americas revenue fell", "implication": "Check the plan.", "body": "From the plan.",
			"metric_ids": []string{s.revenue}, "members": map[string][]string{s.geoDim: {"AMER"}}})
	case lastTool == "":
		call("query_grid", map[string]any{"grid_id": s.gridID, "metric_ids": []string{s.revenue}, "filters": map[string]string{s.geoDim: "EMEA"}})
	case strings.Contains(lastTool, `"rows"`):
		title := "EMEA revenue is " + withCommas(firstValue(json.RawMessage(lastTool)))
		if strings.Contains(question, "made-up") {
			title = "EMEA revenue will be 9,999,999"
		}
		implication := "Check the plan."
		if strings.Contains(question, "no meaning") {
			implication = "" // a finding that does not say what it means
		}
		args := map[string]any{"kind": "fact", "title": title, "implication": implication, "body": "From the plan.",
			"metric_ids": []string{s.revenue}, "members": map[string][]string{s.geoDim: {"EMEA"}}}
		if strings.Contains(question, "no metric") {
			delete(args, "metric_ids") // it would show on no dashboard
		}
		if strings.Contains(question, "filed as kind F") {
			args["kind"] = "forecast" // read from the grid, not forecast: a fact
		}
		if strings.Contains(question, "asking about another member") {
			args["mapping"] = map[string]any{"external": "Acme Cola", "sure": false, "members": map[string][]string{s.geoDim: {"AMER"}}}
		}
		call("record_insight", args)
	case strings.Contains(lastTool, "insight_id"):
		reply["content"] = "Kept it."
	default:
		reply["content"] = "Not kept."
	}
}

// The AI Advisor's insights (7d): kept from what a turn read, listed for the
// widgets about their metric and members, acknowledged and dismissed by the
// person, gone when what they are about is hidden from them, nobody else's,
// and refused with a figure no result holds.
// Requirements: ROL-03, SEC-01, UX-02
func TestAdvisorInsights(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	// A finding that does not say what it means is not kept (owner,
	// 2027-01-01): the AI is told to say it.
	if a := d.ask(d.westRep, conv, "Insight on EMEA revenue, with no meaning"); a["content"] != "Not kept." {
		t.Fatalf("a finding without its implication: %v", a)
	}
	// One about no metric would show nowhere; one asking about a member it is
	// not about asks about the wrong thing: neither is kept.
	for _, q := range []string{"Insight on EMEA revenue, with no metric", "Insight on EMEA revenue, asking about another member", "Insight on EMEA revenue, filed as kind F"} {
		if a := d.ask(d.westRep, conv, q); a["content"] != "Not kept." {
			t.Fatalf("%s: %v", q, a)
		}
	}
	if a := d.ask(d.westRep, conv, "Insight on EMEA revenue"); a["content"] != "Kept it." {
		t.Fatalf("an insight: %v", a)
	}
	list := func(persona, metric, filters, closed string) []any {
		q := modelQ + "&metric_ids=" + metric + "&filters=" + url.QueryEscape(filters) + closed
		return d.call("GET", "/api/advisor/insights"+q, persona, nil)["insights"].([]any)
	}
	got := list(d.westRep, d.metric["revenue"], "{}", "")
	// The figure read is the region's real revenue, not an empty read's 0
	// (a total was once sent to the AI as null).
	if len(got) == 1 && strings.TrimPrefix(got[0].(map[string]any)["title"].(string), "EMEA revenue is ") == "0" {
		t.Fatalf("the finding's figure came from an empty read: %v", got[0])
	}
	if len(got) != 1 || !strings.HasPrefix(got[0].(map[string]any)["title"].(string), "EMEA revenue is ") ||
		got[0].(map[string]any)["body"] != "Check the plan.\n\nFrom the plan." {
		t.Fatalf("the revenue widget's insights, the implication leading its text: %v", got)
	}
	id := idOf(got[0].(map[string]any))
	if n := len(list(d.westRep, d.metric["cost"], "{}", "")); n != 0 {
		t.Fatalf("a cost widget shows %d", n)
	}
	if n := len(list(d.westRep, "", `{"`+d.geoDim+`":"AMER"}`, "")); n != 0 {
		t.Fatalf("with AMER chosen on the dashboard: %d", n)
	}
	if n := len(list(d.westRep, "", `{"`+d.geoDim+`":"EMEA"}`, "")); n != 1 {
		t.Fatalf("with EMEA chosen: %d", n)
	}
	// Nobody else's.
	if n := len(list(d.eastRep, "", "{}", "")); n != 0 {
		t.Fatalf("another person sees %d", n)
	}
	if status, _ := d.req("POST", "/api/advisor/insights/"+id+"/dismiss", d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("another person dismissed it: %d", status)
	}
	// The person acknowledges and dismisses it; closed ones on asking.
	if st := d.call("POST", "/api/advisor/insights/"+id+"/acknowledge", d.westRep, nil)["status"]; st != "acknowledged" {
		t.Fatalf("acknowledged: %v", st)
	}
	d.call("POST", "/api/advisor/insights/"+id+"/dismiss", d.westRep, nil)
	if len(list(d.westRep, "", "{}", "")) != 0 || len(list(d.westRep, "", "{}", "&closed=1")) != 1 {
		t.Fatal("a dismissed insight")
	}
	d.call("POST", "/api/advisor/insights/"+id+"/reopen", d.westRep, nil)
	// Asked about it ("Ask about it"): the finding's own text goes with the
	// question, not only its title; another's finding id adds nothing.
	body := fmt.Sprint(got[0].(map[string]any)["body"])
	d.call("POST", "/api/advisor/conversations/"+conv+"/messages", d.westRep, map[string]any{"text": "What is revenue in EMEA?",
		"context": map[string]any{"widget": "the insight", "widget_type": "advisor_insights", "insight_id": id}})
	for deadline := time.Now().Add(30 * time.Second); ; {
		msgs := d.call("GET", "/api/advisor/conversations/"+conv, d.westRep, nil)["messages"].([]any)
		if msgs[len(msgs)-1].(map[string]any)["status"] != "pending" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no answer about the insight")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ai.mu.Lock()
	sent, _ := json.Marshal(ai.requests[len(ai.requests)-1])
	ai.mu.Unlock()
	first, _, _ := strings.Cut(body, "\n")
	if first == "" || !strings.Contains(string(sent), `\"text\":\"`+first) || strings.Contains(string(sent), id) {
		t.Fatalf("asked about the insight, the AI was sent: %.600s", sent)
	}
	// EMEA hidden from them: the insight about it is not shown any more.
	d.setAccessRules(d.westRepID, member(d.geo["EMEA"], "hidden"))
	if n := len(list(d.westRep, "", "{}", "")); n != 0 {
		t.Fatalf("an insight about a hidden region: %d", n)
	}
	d.setAccessRules(d.westRepID)
	if n := len(list(d.westRep, "", "{}", "")); n != 1 {
		t.Fatalf("visible again: %d", n)
	}
	// A made-up figure: refused by the tool.
	if a := d.ask(d.westRep, conv, "Insight on EMEA revenue, made-up"); a["content"] != "Not kept." {
		t.Fatalf("a made-up insight: %v", a)
	}
	// SEC-01: a finding about what the person cannot see is refused and
	// nothing is kept for them (Reed, the Americas hidden from him).
	d.setAccessRules(d.roID, member(d.geo["AMER"], "hidden"))
	defer d.setAccessRules(d.roID)
	rconv := idOf(d.call("POST", "/api/advisor/conversations", d.ro, map[string]any{"model_id": d.modelID}))
	if a := d.ask(d.ro, rconv, "Insight on the Americas"); a["content"] != "Not kept." {
		t.Fatalf("a finding about the Americas for Reed: %v", a)
	}
	var reeds int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.advisor_insight WHERE user_id = $1::uuid`, d.roID).Scan(&reeds); err != nil || reeds != 0 {
		t.Fatalf("findings kept for Reed: %d (%v)", reeds, err)
	}
}

// The AI Advisor creates a scenario (7c): only in a dimension business users
// maintain, as the person, through their own route; the policy's "off" is
// kept.
func TestAdvisorScenario(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never became ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	exists := func() bool {
		var n int
		_ = d.pool.QueryRow(context.Background(), `SELECT count(*) FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = 'ADV_CASE'`, d.prodDim).Scan(&n)
		return n == 1
	}
	// Not a dimension business users maintain: refused.
	if a := d.ask(d.westRep, conv, "Scenario please"); a["content"] != "Not added." || exists() {
		t.Fatalf("a dimension its developer maintains: %v", a)
	}
	d.call("PATCH", "/api/developer/dimensions/"+d.prodDim, d.dev, map[string]any{"business_maintained": true})
	// The policy's off is kept.
	d.call("PUT", "/api/developer/action-policy"+modelQ, d.dev, map[string]any{"action": "create_scenarios", "mode": "off"})
	if a := d.ask(d.westRep, conv, "Scenario please"); a["content"] != "Not added." || exists() {
		t.Fatalf("with the policy off: %v", a)
	}
	// Automatic (the default): added, as the person, under Hardware.
	d.call("PUT", "/api/developer/action-policy"+modelQ, d.dev, map[string]any{"action": "create_scenarios", "mode": ""})
	if a := d.ask(d.westRep, conv, "Scenario please"); a["content"] != "Added." || !exists() {
		t.Fatalf("added: %v", a)
	}
}

// The AI Advisor drafts a model's description (7e, CTX-03): a business admin
// asks, the draft comes back from reading tools only, and nothing is saved.
// Requirements: CTX-01, CTX-03, INT-01
func TestAdvisorDescribeModel(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	path := "/api/business-admin/models/" + d.modelID + "/description/suggest"
	before := d.call("GET", "/api/business-admin/models/"+d.modelID+"/description", d.admin, nil)["description"]
	var job string
	deadline := time.Now().Add(15 * time.Second)
	for job == "" {
		status, raw := d.req("POST", path, d.admin, nil)
		if status == http.StatusAccepted {
			var out map[string]any
			_ = json.Unmarshal(raw, &out)
			job = out["job_id"].(string)
		} else if time.Now().After(deadline) {
			t.Fatalf("start a draft: %d %s", status, raw)
		} else {
			time.Sleep(200 * time.Millisecond)
		}
	}
	var got map[string]any
	for until := time.Now().Add(30 * time.Second); time.Now().Before(until); {
		got = d.call("GET", path+"/"+job, d.admin, nil)
		if got["status"] == "succeeded" || got["status"] == "failed" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got["draft"] != "Plans sales by region and product, from the plan and the actuals people enter." {
		t.Fatalf("the draft: %v", got)
	}
	if after := d.call("GET", "/api/business-admin/models/"+d.modelID+"/description", d.admin, nil)["description"]; after != before {
		t.Fatalf("the description changed: %v", after)
	}
	// Another person cannot read it; a business user cannot ask.
	if status, _ := d.req("GET", path+"/"+job, d.dev, nil); status != http.StatusNotFound {
		t.Fatalf("another person read the draft: %d", status)
	}
	if status, _ := d.req("POST", path, d.westRep, nil); status != http.StatusForbidden {
		t.Fatalf("a business user asked for a draft: %d", status)
	}
	// It read with the reading tools only.
	var tools []string
	rows, _ := d.pool.Query(context.Background(), `SELECT tool FROM service.advisor_evidence WHERE job_id = $1::uuid AND tool NOT IN ('context', 'ai_call')`, job)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		tools = append(tools, s)
	}
	rows.Close()
	if strings.Join(tools, ",") != "list_grids" {
		t.Fatalf("its readings: %v", tools)
	}
}

// Runs the policy asks the person to approve (7c): the forecast is proposed,
// nothing runs until the person approves, then it starts as them once, and
// the AI reads its result in the conversation.
// Requirements: ACT-03, ACT-04
func TestAdvisorRunApproval(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	d.call("PUT", "/api/developer/action-policy"+modelQ, d.dev, map[string]any{"action": "run_forecasts", "mode": "approval"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	go d.fakeForecaster(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)["ready"] != true ||
		d.call("GET", "/api/services/status", d.dev, nil)["forecasting"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	jobs := func() int {
		var n int
		_ = d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.job WHERE service = 'forecasting'`).Scan(&n)
		return n
	}
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	if a := d.ask(d.westRep, conv, "What is the revenue forecast for next quarter?"); a["content"] != "Approve the run below." {
		t.Fatalf("with approval: %v", a)
	}
	p := d.lastProposal(d.westRep, conv)
	if p["kind"] != "run" || p["status"] != "proposed" || jobs() != 0 {
		t.Fatalf("proposed, nothing run: %v, %d jobs", p, jobs())
	}
	out := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil)
	if out["status"] != "applied" || jobs() != 1 {
		t.Fatalf("approved: %v, %d jobs", out, jobs())
	}
	if again := d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/approve", d.westRep, nil); again["status"] != "applied" || jobs() != 1 {
		t.Fatalf("approved again: %v, %d jobs", again, jobs())
	}
	var requester string
	if err := d.pool.QueryRow(context.Background(), `SELECT requested_by::text FROM service.job WHERE service = 'forecasting'`).Scan(&requester); err != nil || requester != d.westRepID {
		t.Fatalf("the run's person: %q %v", requester, err)
	}
	if a := d.ask(d.westRep, conv, "What is the result of the approved run?"); !strings.Contains(fmt.Sprint(a["content"]), "720,500") {
		t.Fatalf("its result: %v", a)
	}
}

// Investigations (stage 8a): a rule's grid change starts one investigation per
// person of its roles who may see the change, none for one who may not; each
// runs as its person and keeps its finding for them; a second change brings
// the finding up to date instead of repeating it; the checkpoint moves.
// Requirements: ROL-03, RUN-01, TRG-01, TRG-02
func TestAdvisorInvestigations(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Reps"})["id"].(string)
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.eastRepID})
	d.setAccessRules(d.eastRepID, member(d.geo["EMEA"], "hidden"))

	// Settings are checked.
	for _, bad := range []map[string]any{{"role_ids": []string{}, "brief": "x"}, {"role_ids": []string{role}, "brief": ""}} {
		if status, _ := d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Bad", "trigger_type": "grid_change",
			"action": "advisor", "advisor": bad}); status != http.StatusBadRequest {
			t.Fatalf("bad settings %v: %d", bad, status)
		}
	}
	rule := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Watch revenue", "trigger_type": "grid_change",
		"source_grid_id": d.gridID, "action": "advisor",
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Tell them if revenue moved in their region.", "research": false, "notify": false}}))
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/services/status", d.dev, nil)["advisor"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never ran")
		}
		time.Sleep(100 * time.Millisecond)
	}
	investigations := func() (all, west int) {
		_ = d.pool.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE requested_by = $1::uuid AND status = 'succeeded')
			FROM service.job WHERE kind = 'investigation'`, d.westRepID).Scan(&all, &west)
		return
	}
	insights := func(user string) int {
		var n int
		_ = d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.advisor_insight WHERE user_id = $1::uuid AND source = 'investigation'`, user).Scan(&n)
		return n
	}
	if status, body := d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 777000); status != http.StatusOK {
		t.Fatalf("write: %d %s", status, body)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		if _, west := investigations(); west == 1 {
			break
		}
		if time.Now().After(deadline) {
			all, west := investigations()
			t.Fatalf("investigations: %d, West's done %d", all, west)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if all, _ := investigations(); all != 1 {
		var payload string
		_ = d.pool.QueryRow(context.Background(), `SELECT trigger_payload::text FROM workflow.execution WHERE rule_id = $1::uuid ORDER BY started_at DESC LIMIT 1`, rule).Scan(&payload)
		t.Fatalf("one investigation, for the person who may see the change: %d (fired with %s)", all, payload)
	}
	if insights(d.westRepID) != 1 || insights(d.eastRepID) != 0 {
		t.Fatalf("findings: West %d, East %d", insights(d.westRepID), insights(d.eastRepID))
	}
	// Told what changed, in words (owner's demo, 2027-01-01): the metric and
	// members by name, before and after, who and when.
	ai.mu.Lock()
	var asked string
	for _, r := range ai.requests {
		if raw, _ := json.Marshal(r); strings.Contains(string(raw), "Investigation") {
			asked = string(raw)
		}
	}
	ai.mu.Unlock()
	if !strings.Contains(asked, "What changed: revenue for") || !strings.Contains(asked, "United Kingdom (UK)") || !strings.Contains(asked, "from 900000 to 777000, by Wes Trep") {
		i := strings.Index(asked, "What fired it")
		t.Fatalf("the investigation was not told the change: %.900s", asked[max(0, i):])
	}
	// Given the ids its tools take, as the person sees them (owner,
	// 2027-01-01: fewer calls finding them): the grid's and the members',
	// never a member hidden from them.
	knowledgeOf := func(user string) string {
		var k string
		_ = d.pool.QueryRow(context.Background(), `SELECT e.result->>'knowledge' FROM service.advisor_evidence e JOIN service.job j ON j.id = e.job_id
			WHERE e.tool = 'context' AND j.requested_by = $1::uuid ORDER BY e.created_at DESC LIMIT 1`, user).Scan(&k)
		return k
	}
	if k := knowledgeOf(d.westRepID); !strings.Contains(k, "Ids for the tools") || !strings.Contains(k, d.gridID) || !strings.Contains(k, "EMEA") {
		t.Fatalf("West's context lacks the ids: %.1500s", k)
	}
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	eastConv := idOf(d.call("POST", "/api/advisor/conversations", d.eastRep, map[string]any{"model_id": d.modelID}))
	d.ask(d.eastRep, eastConv, "Hello")
	if k := knowledgeOf(d.eastRepID); !strings.Contains(k, d.gridID) || strings.Contains(k, "EMEA") {
		t.Fatalf("East's context (EMEA hidden from them): %.1500s", k)
	}
	var note string
	_ = d.pool.QueryRow(context.Background(), `SELECT COALESCE(error, '') FROM workflow.execution WHERE rule_id = $1::uuid ORDER BY started_at DESC LIMIT 1`, rule).Scan(&note)
	if !strings.Contains(note, "1 investigation queued") || !strings.Contains(note, "1 person could not see what changed") {
		t.Fatalf("the run's note: %q", note)
	}
	var success *time.Time
	if err := d.pool.QueryRow(context.Background(), `SELECT last_success_at FROM service.advisor_checkpoint WHERE rule_id = $1::uuid AND user_id = $2::uuid`,
		rule, d.westRepID).Scan(&success); err != nil || success == nil {
		t.Fatalf("West's checkpoint: %v %v", success, err)
	}
	// Another change: the same finding brought up to date, not repeated.
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 778000)
	deadline = time.Now().Add(30 * time.Second)
	for {
		if _, west := investigations(); west == 2 {
			break
		}
		if time.Now().After(deadline) {
			rows, _ := d.pool.Query(context.Background(), `SELECT status::text, COALESCE(error, ''), trigger_payload::text FROM workflow.execution WHERE rule_id = $1::uuid ORDER BY started_at`, rule)
			var runs []string
			for rows.Next() {
				var st, e, p string
				_ = rows.Scan(&st, &e, &p)
				runs = append(runs, st+" | "+e+" | "+p)
			}
			rows.Close()
			jrows, _ := d.pool.Query(context.Background(), `SELECT status, COALESCE(error, ''), COALESCE(idempotency_key, '') FROM service.job WHERE kind = 'investigation' ORDER BY created_at`)
			for jrows.Next() {
				var st, e, k string
				_ = jrows.Scan(&st, &e, &k)
				runs = append(runs, "job "+st+" | "+e+" | "+k)
			}
			jrows.Close()
			t.Fatalf("the second investigation did not run; the rule's runs:\n%s", strings.Join(runs, "\n"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if insights(d.westRepID) != 1 {
		t.Fatalf("an equivalent finding was repeated: %d", insights(d.westRepID))
	}
}
