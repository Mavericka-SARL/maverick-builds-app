package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A follow-up (stage 8; TRG-01): a rule that reviews what is open runs only
// for the people with something open, and its investigation is told what.
// Requirements: MEM-01
func TestAdvisorFollowUp(t *testing.T) {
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
	d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Watch revenue", "trigger_type": "grid_change",
		"source_grid_id": d.gridID, "action": "advisor",
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Tell them if revenue moved in their region.", "research": false, "notify": false}})
	followUp := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Follow up", "trigger_type": "manual", "action": "advisor",
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Review what is open.", "research": false, "notify": false, "follow_up": true}}))
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/services/status", d.dev, nil)["advisor"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never ran")
		}
		time.Sleep(100 * time.Millisecond)
	}
	db := context.Background()
	ended := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			var done int
			_ = d.pool.QueryRow(db, `SELECT count(*) FROM service.job WHERE kind = 'investigation' AND status IN ('succeeded', 'failed')`).Scan(&done)
			if done >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("investigations ended: %d, want %d", done, n)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	// A change in the UK: West (who sees it) keeps a finding; East does not.
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 777000)
	ended(1)
	// The follow-up: for West, about his finding; not for East.
	d.call("POST", "/api/automation/trigger/"+followUp, d.dev, map[string]any{})
	ended(2)
	var n int
	var who string
	_ = d.pool.QueryRow(db, `SELECT count(*), max(requested_by::text) FROM service.job WHERE kind = 'investigation' AND input->>'open_items' <> ''`).Scan(&n, &who)
	if n != 1 || who != d.westRepID {
		t.Fatalf("follow-ups: %d, for %s (West is %s)", n, who, d.westRepID)
	}
	var note string
	_ = d.pool.QueryRow(db, `SELECT COALESCE(error, '') FROM workflow.execution WHERE rule_id = $1::uuid ORDER BY started_at DESC LIMIT 1`, followUp).Scan(&note)
	if !strings.Contains(note, "1 investigation queued") || !strings.Contains(note, "1 person had nothing open to follow up") {
		t.Fatalf("the run's note: %q", note)
	}
	ai.mu.Lock()
	told := false
	for _, req := range ai.requests {
		raw, _ := json.Marshal(req)
		told = told || (strings.Contains(string(raw), "A follow-up: review what is open") && strings.Contains(string(raw), "Revenue moved in the United Kingdom"))
	}
	ai.mu.Unlock()
	if !told {
		t.Fatal("the follow-up was not told what is open")
	}
}
