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

// A developer adds the AI Advisor's insights by hand and corrects or
// withdraws those it made (stage 9, D31): each person gets only what they may
// see; what they see says who added or corrected it; notifications are sent
// as each person chose and corrected where they were shown; the Advisor keeps
// a developer's words and does not raise a withdrawn finding again; a
// person's own chat findings are not the developer's to see.
// Requirements: SEC-01, UX-02
func TestDeveloperInsights(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-chat-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ai := &scriptedAI{gridID: d.gridID, geoDim: d.geoDim, revenue: d.metric["revenue"], prodDim: d.prodDim, periodDim: d.periodDim}
	aiSrv := httptest.NewServer(ai)
	t.Cleanup(aiSrv.Close)
	modelQ := "?model_id=" + d.modelID
	db := context.Background()
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Reps"})["id"].(string)
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.eastRepID})
	d.setAccessRules(d.eastRepID, member(d.geo["EMEA"], "hidden"))
	var devName string
	if err := d.pool.QueryRow(db, `SELECT COALESCE(NULLIF(display_name, ''), email) FROM identity.user WHERE keycloak_sub = $1`, d.dev).Scan(&devName); err != nil || devName == "" {
		t.Fatalf("the developer's name: %q %v", devName, err)
	}
	mine := func(persona string) map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		for _, x := range d.call("GET", "/api/advisor/insights"+modelQ, persona, nil)["insights"].([]any) {
			in := x.(map[string]any)
			out[in["title"].(string)] = in
		}
		return out
	}
	listed := func() map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		for _, x := range d.call("GET", "/api/developer/advisor-insights"+modelQ, d.dev, nil)["insights"].([]any) {
			in := x.(map[string]any)
			out[in["title"].(string)] = in
		}
		return out
	}

	// Only the model's developers.
	if status, _ := d.req("GET", "/api/developer/advisor-insights"+modelQ, d.westRep, nil); status == http.StatusOK {
		t.Fatal("a business user listed the developer's insights")
	}
	list := d.call("GET", "/api/developer/advisor-insights"+modelQ, d.dev, nil)
	if !strings.Contains(fmt.Sprint(list["roles"]), "Reps") || len(list["people"].([]any)) < 2 || list["notify_enabled"] != false {
		t.Fatalf("the audience: %v", list)
	}

	// For the role, about the UK: West gets it; East may not see the UK.
	ukTitle := "Easter falls in March next year"
	uk := map[string]any{"kind": "fact", "title": ukTitle, "body": "Expect sales to move from April to March.",
		"metric_ids": []string{d.metric["revenue"]}, "members": map[string][]string{d.geoDim: {"UK"}}, "role_ids": []string{role}}
	added := d.call("POST", "/api/developer/advisor-insights"+modelQ, d.dev, uk)
	if added["people"] != float64(1) || len(added["skipped"].([]any)) != 1 {
		t.Fatalf("added: %v", added)
	}
	ukID := added["id"].(string)
	if in := mine(d.westRep)[ukTitle]; in == nil || in["added_by"] != devName {
		t.Fatalf("West's copy: %v", mine(d.westRep))
	}
	if _, ok := mine(d.eastRep)[ukTitle]; ok {
		t.Fatal("East got a finding about a member hidden from them")
	}
	// For East alone, about the UK: nobody may see it, so nothing is kept.
	if status, body := d.req("POST", "/api/developer/advisor-insights"+modelQ, d.dev, map[string]any{"kind": "fact", "title": "Only for East",
		"members": map[string][]string{d.geoDim: {"UK"}}, "user_ids": []string{d.eastRepID}}); status != http.StatusBadRequest ||
		!strings.Contains(string(body), "cannot see") {
		t.Fatalf("for nobody who may see it: %d %s", status, body)
	}
	// A misspelt field is refused, not dropped.
	if status, _ := d.req("POST", "/api/developer/advisor-insights"+modelQ, d.dev, map[string]any{"kind": "fact", "title": "x", "roles": []string{role}}); status != http.StatusBadRequest {
		t.Fatalf("a misspelt field: %d", status)
	}

	// Telling them: refused while notifications are off in the model.
	if status, _ := d.req("POST", "/api/developer/advisor-insights/"+ukID+"/notify"+modelQ, d.dev, nil); status != http.StatusBadRequest {
		t.Fatalf("told with notifications off: %d", status)
	}
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"notify_enabled": true})
	if told := d.call("POST", "/api/developer/advisor-insights/"+ukID+"/notify"+modelQ, d.dev, nil); told["sent"] != float64(1) {
		t.Fatalf("told: %v", told)
	}
	note := func() (vars map[string]string) {
		_ = d.pool.QueryRow(db, `SELECT template_vars FROM notification.notification WHERE recipient_user_id = $1::uuid AND channel = 'in_app'
			AND template_id = 'advisor_finding' ORDER BY created_at LIMIT 1`, d.westRepID).Scan(&vars)
		return
	}
	if v := note(); v["subject"] != ukTitle || !strings.Contains(v["message"], "From "+devName) || strings.Contains(v["external_message"], "Easter") {
		t.Fatalf("the notification: %v", v)
	}

	// Corrected: every copy, what its notification shows, and told again.
	fixed := "Easter falls in late March next year"
	c := d.call("PATCH", "/api/developer/advisor-insights/"+ukID+modelQ, d.dev, map[string]any{"title": fixed,
		"summary": "Sales move from April to late March.", "tell_again": true})
	if c["people"] != float64(1) || c["sent"] != float64(1) {
		t.Fatalf("corrected: %v", c)
	}
	if in := mine(d.westRep)[fixed]; in == nil || in["corrected_by"] != devName || in["corrected_at"] == nil {
		t.Fatalf("West's corrected copy: %v", mine(d.westRep))
	}
	if v := note(); v["subject"] != fixed || !strings.Contains(v["message"], "late March") || !strings.Contains(v["message"], "Corrected by "+devName) {
		t.Fatalf("the first notification once corrected: %v", v)
	}
	var again string
	_ = d.pool.QueryRow(db, `SELECT template_vars->>'subject' FROM notification.notification WHERE recipient_user_id = $1::uuid AND channel = 'in_app'
		AND template_id = 'advisor_finding' ORDER BY created_at DESC LIMIT 1`, d.westRepID).Scan(&again)
	if again != "Corrected: "+fixed {
		t.Fatalf("told again: %q", again)
	}
	if o, _ := listed()[fixed]["original"].(map[string]any); o["title"] != ukTitle {
		t.Fatalf("what it said first: %v", listed()[fixed])
	}

	// For everyone, withdrawn and restored; withdrawn, the person cannot
	// reopen it.
	all := d.call("POST", "/api/developer/advisor-insights"+modelQ, d.dev, map[string]any{"kind": "recommendation",
		"title": "Check the price list before the next import", "metric_ids": []string{d.metric["revenue"]}})
	if all["people"].(float64) < 2 {
		t.Fatalf("for everyone: %v", all)
	}
	allID := all["id"].(string)
	d.call("POST", "/api/developer/advisor-insights/"+allID+"/withdraw"+modelQ, d.dev, nil)
	if _, ok := mine(d.eastRep)["Check the price list before the next import"]; ok {
		t.Fatal("a withdrawn insight is still shown")
	}
	var eastCopy string
	_ = d.pool.QueryRow(db, `SELECT id::text FROM service.advisor_insight WHERE user_id = $1::uuid AND title = 'Check the price list before the next import'`,
		d.eastRepID).Scan(&eastCopy)
	if status, _ := d.req("POST", "/api/advisor/insights/"+eastCopy+"/reopen", d.eastRep, nil); status != http.StatusNotFound {
		t.Fatalf("a person reopened a withdrawn insight: %d", status)
	}
	d.call("POST", "/api/developer/advisor-insights/"+allID+"/restore"+modelQ, d.dev, nil)
	if _, ok := mine(d.eastRep)["Check the price list before the next import"]; !ok {
		t.Fatal("a restored insight is not shown")
	}

	// A person's own chat finding is not listed for the developer, nor theirs
	// to correct.
	var chatID string
	if err := d.pool.QueryRow(db, `INSERT INTO service.advisor_insight (application_id, model_id, user_id, kind, title, source)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'fact', 'From my own chat', 'chat') RETURNING id::text`, d.appID, d.modelID, d.westRepID).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	if _, ok := listed()["From my own chat"]; ok {
		t.Fatal("a person's chat finding was listed for the developer")
	}
	if status, _ := d.req("PATCH", "/api/developer/advisor-insights/"+chatID+modelQ, d.dev, map[string]any{"title": "Changed"}); status != http.StatusNotFound {
		t.Fatalf("a developer corrected a person's chat finding: %d", status)
	}

	// The Advisor's own finding: corrected by the developer, it keeps the
	// developer's words when the Advisor finds it again; withdrawn, it is
	// not kept again.
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go d.advisorWorker(ctx, aiSrv)
	d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Watch revenue", "trigger_type": "grid_change",
		"source_grid_id": d.gridID, "action": "advisor",
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Tell them if revenue moved in their region.", "research": false, "notify": false}})
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/services/status", d.dev, nil)["advisor"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never ran")
		}
		time.Sleep(100 * time.Millisecond)
	}
	done := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			var ok int
			_ = d.pool.QueryRow(db, `SELECT count(*) FROM service.job WHERE kind = 'investigation' AND status = 'succeeded'`).Scan(&ok)
			if ok >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("investigations done: %d, want %d", ok, n)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	aiTitle := "Revenue fell in the United Kingdom"
	ai.mu.Lock()
	ai.finding = aiTitle
	ai.mu.Unlock()
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 777000)
	done(1)
	found := listed()[aiTitle]
	if found == nil || found["source"] != "investigation" {
		t.Fatalf("the Advisor's finding, for the developer: %v", listed())
	}
	ours := "Revenue fell in the UK after the price rise"
	d.call("PATCH", "/api/developer/advisor-insights/"+found["id"].(string)+modelQ, d.dev, map[string]any{"title": ours})
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 778000)
	done(2)
	if w := mine(d.westRep); w[ours] == nil || w[aiTitle] != nil {
		t.Fatalf("the Advisor changed a developer's words: %v", w)
	}
	d.call("POST", "/api/developer/advisor-insights/"+found["id"].(string)+"/withdraw"+modelQ, d.dev, nil)
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 779000)
	done(3)
	if w := mine(d.westRep); w[ours] != nil || w[aiTitle] != nil {
		t.Fatalf("a withdrawn finding came back: %v", w)
	}

	// Corrected to what a person may not see: theirs no more.
	d.setAccessRules(d.westRepID, member(d.geo["US"], "hidden"))
	c = d.call("PATCH", "/api/developer/advisor-insights/"+ukID+modelQ, d.dev, map[string]any{"members": map[string][]string{d.geoDim: {"US"}}})
	if c["people"] != float64(0) || len(c["no_longer_for"].([]any)) != 1 {
		t.Fatalf("corrected to a member West may not see: %v", c)
	}
	if _, ok := mine(d.westRep)[fixed]; ok {
		t.Fatal("West still has a finding about a member hidden from them")
	}
	var events int
	_ = d.pool.QueryRow(db, `SELECT count(*) FROM audit.audit_event WHERE event_type LIKE 'advisor_insight.%'`).Scan(&events)
	if events < 9 {
		t.Fatalf("audit events: %d", events)
	}
}
