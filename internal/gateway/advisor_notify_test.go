package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Notifications (stage 8; UX-03, UX-04): off until a developer turns them on
// in the model; an investigation then tells its person of a finding it kept,
// once a day at most; the link opens the dashboard that shows it, with its
// members chosen, and is stale once the person may no longer see it; a person
// who chose a digest gets their findings together at their hour.
// Requirements: TRG-02, UX-03, UX-04
func TestAdvisorNotifications(t *testing.T) {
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
	rule := idOf(d.call("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Watch revenue", "trigger_type": "grid_change",
		"source_grid_id": d.gridID, "action": "advisor",
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Tell them if revenue moved in their region.", "research": false, "notify": true}}))
	_ = rule
	deadline := time.Now().Add(10 * time.Second)
	for d.call("GET", "/api/services/status", d.dev, nil)["advisor"].(map[string]any)["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("the Advisor never ran")
		}
		time.Sleep(100 * time.Millisecond)
	}
	db := context.Background()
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
	notes := func() (n int, last map[string]string, resource, resourceID string) {
		_ = d.pool.QueryRow(db, `SELECT count(*) FROM notification.notification WHERE recipient_user_id = $1::uuid AND template_id LIKE 'advisor%'`,
			d.westRepID).Scan(&n)
		_ = d.pool.QueryRow(db, `SELECT template_vars, COALESCE(resource_type, ''), COALESCE(resource_id::text, '') FROM notification.notification
			WHERE recipient_user_id = $1::uuid AND template_id LIKE 'advisor%' ORDER BY created_at DESC LIMIT 1`, d.westRepID).Scan(&last, &resource, &resourceID)
		return
	}

	// Off in the model: the investigation is not offered notify.
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 777000)
	done(1)
	if n, _, _, _ := notes(); n != 0 {
		t.Fatalf("notified with notifications off in the model: %d", n)
	}
	// A business user cannot turn them on; a developer can, apart from the chat.
	if status, _ := d.req("PUT", "/api/developer/advisor-settings"+modelQ, d.westRep, map[string]any{"notify_enabled": true}); status != http.StatusForbidden {
		t.Fatalf("a business user turned notifications on: %d", status)
	}
	if s := d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"notify_enabled": true}); s["notify_enabled"] != true || s["chat_enabled"] == true {
		t.Fatalf("settings: %v", s)
	}
	if p := d.call("GET", "/api/advisor/notify-pref"+modelQ, d.westRep, nil); p["notify_enabled"] != true || p["delivery"] != "now" {
		t.Fatalf("West's choice: %v", p)
	}

	// On: told at once, with the finding's title in the console and nothing
	// of it in what leaves the server.
	ai.mu.Lock()
	ai.finding = "Revenue fell in the United Kingdom"
	ai.mu.Unlock()
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 778000)
	done(2)
	n, vars, resource, insightID := notes()
	if n != 1 || resource != "advisor_insight" || vars["subject"] != "Revenue fell in the United Kingdom" ||
		!strings.Contains(vars["message"], "Recommended: Check the plan.") {
		t.Fatalf("the notification: %d %s %v", n, resource, vars)
	}
	if strings.Contains(vars["external_subject"]+vars["external_message"], "United Kingdom") || vars["external_message"] == "" {
		t.Fatalf("mail would carry the finding: %v", vars)
	}
	// The same finding again within a day: brought up to date, not told again.
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 779000)
	done(3)
	if n, _, _, _ := notes(); n != 1 {
		t.Fatalf("the same finding was told twice: %d", n)
	}

	// The link: the dashboard with an Insights widget about revenue, before
	// one that only shows its grid, with the finding's member chosen.
	board := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Board", "revision_id": d.revID}))
	d.call("POST", "/api/developer/dashboards/"+board+"/widgets", d.dev, map[string]any{"widget_type": "grid", "ref_id": d.gridID})
	found := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Findings", "revision_id": d.revID}))
	d.call("POST", "/api/developer/dashboards/"+found+"/widgets", d.dev, map[string]any{"widget_type": "advisor_insights",
		"widget_props": map[string]any{"metric_ids": []string{d.metric["revenue"]}}})
	// Only a dashboard open to them counts: their role is granted both, and
	// a third that only another role may open shows the grid too.
	other := idOf(d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Another", "revision_id": d.revID}))
	d.call("POST", "/api/developer/dashboards/"+other+"/widgets", d.dev, map[string]any{"widget_type": "advisor_insights", "widget_props": map[string]any{}})
	if l := d.call("GET", "/api/advisor/insights/"+insightID+"/link", d.westRep, nil); l["dashboard"] != nil {
		t.Fatalf("a dashboard their role is not granted: %v", l)
	}
	d.call("PUT", "/api/business-admin/roles/"+role+"/dashboards", d.admin, map[string]any{"dashboard_ids": []string{board, found}})
	link := d.call("GET", "/api/advisor/insights/"+insightID+"/link", d.westRep, nil)
	dash, _ := link["dashboard"].(map[string]any)
	filters, _ := link["filters"].(map[string]any)
	if link["stale"] != nil || dash == nil || dash["name"] != "Findings" || filters[d.geoDim] != "UK" || link["model_id"] != d.modelID {
		t.Fatalf("the link: %v", link)
	}
	// A selector bar offering regions only takes the region above the
	// finding's country.
	d.call("PATCH", "/api/developer/dashboards/"+found, d.dev, map[string]any{"selector_bar": []map[string]any{
		{"dimension_id": d.geoDim, "default": "AMER", "members": []string{"AMER", "EMEA"}}}})
	if l := d.call("GET", "/api/advisor/insights/"+insightID+"/link", d.westRep, nil); l["filters"].(map[string]any)[d.geoDim] != "EMEA" {
		t.Fatalf("the link with a selector bar of regions: %v", l)
	}
	// The Insights widget shows it with EMEA chosen, not with AMER.
	listed := func(code string) bool {
		got := d.call("GET", "/api/advisor/insights?model_id="+d.modelID+"&metric_ids="+d.metric["revenue"]+
			"&filters="+url.QueryEscape(`{"`+d.geoDim+`":"`+code+`"}`), d.westRep, nil)["insights"].([]any)
		return len(got) > 0
	}
	if !listed("EMEA") || listed("AMER") {
		t.Fatalf("with EMEA chosen: %v; with AMER: %v", listed("EMEA"), listed("AMER"))
	}
	// Someone else's finding is not theirs to open.
	if l := d.call("GET", "/api/advisor/insights/"+insightID+"/link", d.eastRep, nil); l["stale"] == nil || l["dashboard"] != nil {
		t.Fatalf("East opened West's finding: %v", l)
	}
	// Once the United Kingdom is hidden from West, the link is stale.
	d.setAccessRules(d.westRepID, member(d.geo["EMEA"], "hidden"))
	if l := d.call("GET", "/api/advisor/insights/"+insightID+"/link", d.westRep, nil); !strings.Contains(l["stale"].(string), "no longer see") {
		t.Fatalf("a hidden finding's link: %v", l)
	}
	d.setAccessRules(d.westRepID)

	// A digest: kept until West's hour, then one notification for it.
	if status, _ := d.req("PUT", "/api/advisor/notify-pref"+modelQ, d.westRep, map[string]any{"delivery": "digest", "digest_hour": 7, "time_zone": "Nowhere/Else"}); status != http.StatusBadRequest {
		t.Fatalf("an unknown time zone: %d", status)
	}
	d.call("PUT", "/api/advisor/notify-pref"+modelQ, d.westRep, map[string]any{"delivery": "digest", "digest_hour": 7, "time_zone": "Europe/Berlin"})
	ai.mu.Lock()
	ai.finding = "Revenue rose in the United Kingdom"
	ai.mu.Unlock()
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 900000)
	done(4)
	var due time.Time
	if err := d.pool.QueryRow(db, `SELECT due_at FROM service.advisor_notice WHERE user_id = $1::uuid AND sent_at IS NULL`, d.westRepID).Scan(&due); err != nil {
		t.Fatalf("the digest's finding: %v", err)
	}
	if berlin, _ := time.LoadLocation("Europe/Berlin"); due.In(berlin).Hour() != 7 || !due.After(time.Now()) {
		t.Fatalf("due at %s, want the next 07:00 in Berlin", due)
	}
	h := d.svc.h
	sctx := h.scopeFor(db, d.pool)
	if n, err := h.sendAdvisorDigests(sctx); err != nil || n != 0 {
		t.Fatalf("a digest went before its hour: %d %v", n, err)
	}
	if _, err := d.pool.Exec(db, `UPDATE service.advisor_notice SET due_at = now() - interval '1 minute' WHERE sent_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if next, err := AdvisorDigestNextAt(db, d.pool); err != nil || next.IsZero() || next.After(time.Now()) {
		t.Fatalf("the waker's next digest: %s %v", next, err)
	}
	if n, err := h.sendAdvisorDigests(sctx); err != nil || n != 1 {
		t.Fatalf("digests sent: %d %v", n, err)
	}
	n, vars, resource, resourceID := notes()
	if n != 2 || resource != "advisor_digest" || resourceID != d.modelID || !strings.Contains(vars["message"], "Revenue rose in the United Kingdom") ||
		!strings.HasPrefix(vars["subject"], "AI Advisor: 1 finding in") {
		t.Fatalf("the digest: %d %s %s %v", n, resource, resourceID, vars)
	}
	if next, _ := AdvisorDigestNextAt(db, d.pool); !next.IsZero() {
		t.Fatalf("a digest still waits: %s", next)
	}
	// Turned off: nothing more is told.
	d.call("PUT", "/api/advisor/notify-pref"+modelQ, d.westRep, map[string]any{"delivery": "off"})
	ai.mu.Lock()
	ai.finding = "Revenue moved again in the United Kingdom"
	ai.mu.Unlock()
	d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 910000)
	done(5)
	if n, _, _, _ := notes(); n != 2 {
		t.Fatalf("told with notifications off: %d", n)
	}
}

// Requirements: UX-03
func TestNextDigestAt(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 12, 30, 6, 30, 0, 0, berlin)
	if got := nextDigestAt(now, 7, "Europe/Berlin"); !got.Equal(time.Date(2026, 12, 30, 7, 0, 0, 0, berlin)) {
		t.Errorf("before the hour: %s", got)
	}
	if got := nextDigestAt(now, 6, "Europe/Berlin"); !got.Equal(time.Date(2026, 12, 31, 6, 0, 0, 0, berlin)) {
		t.Errorf("after the hour: %s", got)
	}
	// 06:30 in Berlin is 05:30 UTC: 06:00 UTC is still to come that day.
	if got := nextDigestAt(now, 6, "Nowhere/Else"); !got.Equal(time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)) {
		t.Errorf("an unknown zone is UTC: %s", got)
	}
}

func TestSameBranch(t *testing.T) {
	parents := map[string]string{"BEV": "", "BEV-003": "BEV", "BEV-004": "BEV", "FRZ": ""}
	for _, c := range []struct {
		a, b string
		want bool
	}{{"BEV-003", "BEV", true}, {"BEV", "BEV-003", true}, {"BEV-003", "BEV-003", true}, {"BEV-003", "BEV-004", false}, {"BEV-003", "FRZ", false}} {
		if got := sameBranch(parents, c.a, c.b); got != c.want {
			t.Errorf("sameBranch(%s, %s) = %v", c.a, c.b, got)
		}
	}
	if got := lineOf(map[string]string{"A": "B", "B": "A"}, "A"); len(got) != 2 {
		t.Errorf("a loop: %v", got)
	}
}
