package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/logger"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// The AI Developer drafts the AI Advisor's setup (stage 9, DEV-01): it reads
// the setup and how it has done, and its plan sets the chat, notifications
// and destinations, what the Advisor may do per role, and the Library's
// algorithms — nothing before the developer confirms, each through the
// developer's own code, audited as theirs; a plan's check only checks.
// Destinations follow a new live revision.
// Requirements: ACT-01, DEV-01, QAL-01
func TestAIDeveloperAdvisorSetup(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	d.forecastWidgetDemo(t) // the engine is running, with its library
	modelQ := "?model_id=" + d.modelID
	devID := d.userID(d.dev)
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Reps"})["id"].(string)
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	sess, err := aiassistant.NewChatStore(d.pool).CreateSession(ctx, d.appID, d.modelID, devID, "openai", "gpt-4o-mini")
	if err != nil {
		t.Fatal(err)
	}
	confirm := d.aiConfirmer(t, sess.ID)
	settings := func() map[string]any { return d.call("GET", "/api/developer/advisor-settings"+modelQ, d.dev, nil) }

	// Proposed and not confirmed: nothing changes.
	raw, _ := json.Marshal(map[string]any{"chat_enabled": true})
	if _, err := aiassistant.NewProposalStore(d.pool).CreateProposal(ctx, sess.ID,
		[]aiassistant.ProposalStep{{Tool: "set_advisor_settings", Description: "x", Params: raw}}, nil); err != nil {
		t.Fatal(err)
	}
	if settings()["chat_enabled"] == true {
		t.Fatal("a proposal changed the settings before it was confirmed")
	}

	// A plan's check checks and sets nothing; a bad step is refused there.
	h := &handler{log: logger.New("test"), db: tenantdb.NewHandle(d.pool, nil), devMode: true, services: d.svc}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ok, _ := json.Marshal(map[string]any{"chat_enabled": true})
	bad, _ := json.Marshal(map[string]any{"method_id": "prophet", "enabled": true})
	check, _, err := h.runStepsOn(ctx, tx, sess.ID, d.modelID, d.revID, devID, []aiassistant.ProposalStep{
		{Tool: "set_advisor_settings", Description: "chat", Params: ok}, {Tool: "set_forecast_algorithm", Description: "prophet", Params: bad}})
	_ = tx.Rollback(ctx)
	if err != nil || len(check.problems) != 1 || !strings.Contains(check.problems[0], "not offered on this server") || check.failed[0] {
		t.Fatalf("the plan's check: %v %+v", err, check.problems)
	}
	if settings()["chat_enabled"] == true {
		t.Fatal("a plan's check turned the chat on")
	}

	// Confirmed: the switches and a destination named in the AI Developer's
	// draft, kept as the live revision's.
	s := confirm("set_advisor_settings", map[string]any{"chat_enabled": true, "notify_enabled": true,
		"destinations": []map[string]any{{"metric_id": d.metric["target"], "members": map[string][]string{d.geoDim: {"UK"}}}}})
	if s.Status != "success" {
		t.Fatalf("set_advisor_settings: %+v", s)
	}
	st := settings()
	dests, _ := st["destinations"].([]any)
	if st["chat_enabled"] != true || st["notify_enabled"] != true || len(dests) != 1 || dests[0].(map[string]any)["metric_id"] != d.metric["target"] {
		t.Fatalf("the settings: %v", st)
	}
	if s := confirm("set_advisor_policy", map[string]any{"role": "Reps", "action": "save_proposed_values", "mode": "approval"}); s.Status != "success" {
		t.Fatalf("set_advisor_policy: %+v", s)
	}
	if s := confirm("set_advisor_policy", map[string]any{"action": "change_model_structure", "mode": "automatic"}); s.Status != "failed" {
		t.Fatalf("what it may never do was allowed: %+v", s)
	}
	if s := confirm("set_advisor_policy", map[string]any{"role": "Nobody", "action": "run_forecasts", "mode": "off"}); s.Status != "failed" {
		t.Fatalf("a role that is none: %+v", s)
	}
	if s := confirm("set_forecast_algorithm", map[string]any{"method_id": "auto_ets", "enabled": false}); s.Status != "success" {
		t.Fatalf("set_forecast_algorithm: %+v", s)
	}
	ms, err := services.MethodSettings(ctx, d.pool, d.modelID, services.Forecasting)
	if err != nil || ms["auto_ets"].Enabled {
		t.Fatalf("auto_ets is still on: %v %v", ms, err)
	}
	var audited int
	_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM audit.audit_event WHERE actor_user_id = $1::uuid
		AND event_type IN ('advisor_settings.changed', 'advisor_action_policy.changed', 'forecast_method.changed')`, devID).Scan(&audited)
	if audited < 5 {
		t.Fatalf("audited as the developer: %d", audited)
	}

	// What the AI Developer reads of it.
	text, err := h.aiAdvisorSetup(ctx, d.modelID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Chat: on. Notifications: on.", "Reps (id ", "auto_ets", ": off", "Save proposed values", "Reps: approval"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the setup lacks %q:\n%s", want, text)
		}
	}

	// A new live revision: the destination follows it.
	next := idOf(d.call("POST", "/api/developer/revisions", d.dev, map[string]any{"name": "Next", "source_revision_id": d.revID}))
	d.call("PUT", "/api/developer/revisions/"+next+"/activate", d.dev, nil)
	var target string
	_ = d.pool.QueryRow(ctx, `SELECT id::text FROM model.metric_def WHERE revision_id = $1::uuid AND name = 'target'`, next).Scan(&target)
	dests, _ = settings()["destinations"].([]any)
	if target == "" || len(dests) != 1 || dests[0].(map[string]any)["metric_id"] != target {
		t.Fatalf("the destination did not follow the new live revision: %v (its target %s)", dests, target)
	}
}
