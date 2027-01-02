package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// What each person thinks of the AI Advisor's advice (stage 9, MEM-02): kept
// for them alone with their reasons; read into their own later turns, never
// anyone else's; seen and removed by them; a preference suggested from it is
// used only once they keep it, and one they decline is not suggested again.
// Requirements: MEM-02, QAL-01
func TestAdvisorFeedback(t *testing.T) {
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
	// lastSystem is the instructions of the AI's latest request.
	lastSystem := func() string {
		ai.mu.Lock()
		defer ai.mu.Unlock()
		msgs, _ := ai.requests[len(ai.requests)-1]["messages"].([]any)
		for _, m := range msgs {
			if mm, _ := m.(map[string]any); mm["role"] == "system" {
				return fmt.Sprint(mm["content"])
			}
		}
		return ""
	}
	memory := func(persona string) map[string]any {
		return d.call("GET", "/api/advisor/memory"+modelQ, persona, nil)
	}

	// An answer: not helpful, why, and what it should have said.
	conv := idOf(d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID}))
	ans := d.ask(d.westRep, conv, "What is revenue in EMEA?")
	f := d.call("POST", "/api/advisor/feedback", d.westRep, map[string]any{"model_id": d.modelID, "message_id": idOf(ans),
		"verdict": "not_helpful", "reason": "I plan in net revenue", "correction": "Give net revenue, after discounts."})
	if f["about"] != "What is revenue in EMEA?" || f["subject"] != "answer" {
		t.Fatalf("the feedback: %v", f)
	}
	msgs := d.call("GET", "/api/advisor/conversations/"+conv, d.westRep, nil)["messages"].([]any)
	if fb, _ := msgs[len(msgs)-1].(map[string]any)["feedback"].(map[string]any); fb["verdict"] != "not_helpful" {
		t.Fatalf("the answer's feedback: %v", msgs[len(msgs)-1])
	}
	if status, _ := d.req("POST", "/api/advisor/feedback", d.westRep, map[string]any{"model_id": d.modelID, "message_id": idOf(ans), "verdict": "great"}); status != http.StatusBadRequest {
		t.Fatalf("a verdict that is none: %d", status)
	}
	if status, _ := d.req("POST", "/api/advisor/feedback", d.eastRep, map[string]any{"model_id": d.modelID, "message_id": idOf(ans), "verdict": "helpful"}); status != http.StatusNotFound {
		t.Fatalf("East on West's answer: %d", status)
	}

	// A proposal rejected, and a finding dismissed, each with a reason; a
	// finding reopened takes its verdict back.
	if a := d.ask(d.westRep, conv, "Propose 123456 for UK laptops"); a["content"] != "Proposal: proposed." {
		t.Fatalf("the proposal: %v", a)
	}
	p := d.lastProposal(d.westRep, conv)
	d.call("POST", "/api/advisor/proposals/"+idOf(p)+"/reject", d.westRep, map[string]any{"reason": "Laptop prices are fixed until June"})
	d.ask(d.westRep, conv, "Insight on EMEA revenue")
	ins := d.call("GET", "/api/advisor/insights"+modelQ, d.westRep, nil)["insights"].([]any)
	insID := idOf(ins[0].(map[string]any))
	d.call("POST", "/api/advisor/insights/"+insID+"/dismiss", d.westRep, map[string]any{"reason": "EMEA is not mine to plan"})
	byVerdict := func(persona string) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, x := range memory(persona)["feedback"].([]any) {
			out[x.(map[string]any)["verdict"].(string)] = x.(map[string]any)
		}
		return out
	}
	fbs := byVerdict(d.westRep)
	if fbs["rejected"]["reason"] != "Laptop prices are fixed until June" || fbs["rejected"]["about"] != "Raise UK laptops" ||
		fbs["dismissed"]["reason"] != "EMEA is not mine to plan" || fbs["not_helpful"] == nil {
		t.Fatalf("West's feedback: %v", fbs)
	}
	d.call("POST", "/api/advisor/insights/"+insID+"/reopen", d.westRep, nil)
	if _, ok := byVerdict(d.westRep)["dismissed"]; ok {
		t.Fatal("a reopened finding kept its dismissal")
	}

	// West's next turn is told of it; East's is told nothing of West's.
	d.ask(d.westRep, conv, "What is revenue in EMEA?")
	if sys := lastSystem(); !strings.Contains(sys, "I plan in net revenue") || !strings.Contains(sys, "Laptop prices are fixed until June") ||
		!strings.Contains(sys, "not that you were right") || !strings.Contains(sys, "rejected 1 proposal;") {
		t.Fatalf("West's instructions lack their feedback: %s", sys)
	}
	eastConv := idOf(d.call("POST", "/api/advisor/conversations", d.eastRep, map[string]any{"model_id": d.modelID}))
	d.ask(d.eastRep, eastConv, "What is revenue in EMEA?")
	if sys := lastSystem(); strings.Contains(sys, "net revenue") || strings.Contains(sys, "Laptop prices") || strings.Contains(sys, "thought of your advice") {
		t.Fatalf("East's instructions carry West's feedback: %s", sys)
	}

	// A preference suggested from it: not used until kept; kept, used;
	// declined, not suggested again.
	if a := d.ask(d.westRep, conv, "Suggest a preference"); a["content"] != "Suggested." {
		t.Fatalf("the suggestion: %v", a)
	}
	var sug map[string]any
	for _, x := range memory(d.westRep)["memory"].([]any) {
		if m := x.(map[string]any); m["state"] == "suggested" {
			sug = m
		}
	}
	if sug == nil || sug["why"] != "Twice you said you plan in net revenue." {
		t.Fatalf("no suggestion kept: %v", memory(d.westRep)["memory"])
	}
	d.ask(d.westRep, conv, "What is revenue in EMEA?")
	if strings.Contains(lastSystem(), "- Preference: Give net revenue") {
		t.Fatal("a suggestion was used before it was kept")
	}
	d.call("PATCH", "/api/advisor/memory/"+idOf(sug), d.westRep, map[string]any{"state": "active"})
	d.ask(d.westRep, conv, "What is revenue in EMEA?")
	if sys := lastSystem(); !strings.Contains(sys, "Give net revenue, after discounts.") {
		t.Fatalf("a kept suggestion is not used: %s", sys)
	}
	d.call("PATCH", "/api/advisor/memory/"+idOf(sug), d.westRep, map[string]any{"state": "declined"})
	if a := d.ask(d.westRep, conv, "Suggest a preference"); a["content"] != "Not suggested." {
		t.Fatalf("a declined suggestion was suggested again: %v", a)
	}

	// Removed: gone, and only by its person.
	if status, _ := d.req("DELETE", "/api/advisor/feedback/"+idOf(f), d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("East removed West's feedback: %d", status)
	}
	d.call("DELETE", "/api/advisor/feedback/"+idOf(f), d.westRep, nil)
	if _, ok := byVerdict(d.westRep)["not_helpful"]; ok {
		t.Fatal("removed feedback is still there")
	}
	var rows int
	_ = d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.advisor_feedback WHERE user_id = $1::uuid`, d.eastRepID).Scan(&rows)
	if rows != 0 {
		t.Fatalf("East has feedback: %d", rows)
	}
}
