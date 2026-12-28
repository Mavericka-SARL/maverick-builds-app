package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A lost phone (2026-12-27): a tenant administrator removes a person's
// authenticator app; the person and the other administrators are told, it is
// audited; never one's own, and not an identity another workspace shares,
// which a platform administrator resets instead.
func TestResetTwoStep(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	other, ows, octx := f.tenant(t, "Other")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	carl := f.seed(t, actx, "carl", "carl@acme.test", "Carl", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	dan := f.seed(t, actx, "dan", "dan@acme.test", "Dan", "business_user", ws)
	f.seed(t, octx, "dan", "dan@acme.test", "Dan", "business_user", ows) // the same identity in Other
	f.broker.mu.Lock()
	for _, sub := range []string{"bob", "dan"} {
		f.broker.users[sub].OTP = true
	}
	f.broker.mu.Unlock()
	asAnn := call{persona: "ann", tenant: acme}

	reset := func(c call, id string, want int) map[string]any {
		t.Helper()
		code, raw := do(t, f.srv, c, http.MethodDelete, "/api/admin/users/"+id+"/two-step", nil)
		if code != want {
			t.Fatalf("reset %s as %s: %d %s, want %d", id, c.persona, code, raw, want)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	// The list says who Ann may reset: Bob, not herself.
	code, raw := do(t, f.srv, asAnn, http.MethodGet, "/api/admin/users", nil)
	if code != http.StatusOK {
		t.Fatalf("users: %d %s", code, raw)
	}
	for id, want := range map[string]bool{bob: true, ann: false} {
		needle := fmt.Sprintf(`"id":%q`, id)
		i := bytes.Index(raw, []byte(needle))
		if i < 0 {
			t.Fatalf("%s is not listed", id)
		}
		j := bytes.Index(raw[i:], []byte(`"reset_two_step":`))
		if j < 0 || strings.HasPrefix(string(raw[i+j+len(`"reset_two_step":`):]), "true") != want {
			t.Errorf("%s: reset_two_step should be %v", id, want)
		}
	}

	if out := reset(asAnn, bob, http.StatusOK); out["removed"] != float64(1) {
		t.Fatalf("removed: %v, want 1", out["removed"])
	}
	f.broker.mu.Lock()
	if f.broker.users["bob"].OTP {
		t.Error("Bob's authenticator app is still there")
	}
	f.broker.mu.Unlock()
	reset(asAnn, ann, http.StatusForbidden)
	reset(asAnn, dan, http.StatusForbidden) // Other's too: not Ann's to reset
	reset(call{persona: f.pa.persona, tenant: acme}, dan, http.StatusOK)
	_ = other

	db := f.reader.db.For(actx)
	var audited int
	if err := db.QueryRow(f.ctx, `SELECT count(*) FROM audit.audit_event WHERE event_type = 'identity.two_step_reset' AND resource_id = $1`, bob).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audit events of Bob's reset: %d (%v), want 1", audited, err)
	}
	told := map[string]int{}
	rows, err := db.Query(context.Background(), `SELECT recipient_user_id::text FROM notification.notification WHERE template_id = 'security_two_step_reset' AND channel = 'in_app' AND template_vars->>'subject' LIKE '%Bob%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		told[id]++
	}
	if told[bob] != 1 || told[carl] != 1 || told[ann] != 0 {
		t.Errorf("told of Bob's reset: %v; want Bob and Carl, not Ann who did it", told)
	}

	// Whoever holds the lost phone is signed out everywhere (2026-12-28).
	f.broker.mu.Lock()
	signedOut := strings.Join(f.broker.signedOut, ",")
	f.broker.mu.Unlock()
	if signedOut != "bob,dan" {
		t.Errorf("signed out: %s, want Bob and Dan, whose second steps were reset", signedOut)
	}

	// A reset that stops part of the way is recorded and told as one that
	// went through, and says what is left.
	erin := f.seed(t, actx, "erin", "erin@acme.test", "Erin", "business_user", ws)
	f.broker.mu.Lock()
	f.broker.users["erin"].OTP, f.broker.users["erin"].Passkey, f.broker.users["erin"].PasskeyStuck = true, true, true
	f.broker.mu.Unlock()
	code, raw = do(t, f.srv, asAnn, http.MethodDelete, "/api/admin/users/"+erin+"/two-step", nil)
	if code != http.StatusBadGateway || !strings.Contains(string(raw), "after removing 1") {
		t.Fatalf("a reset stopped part of the way: %d %s", code, raw)
	}
	var failed, removed string
	if err := db.QueryRow(f.ctx, `SELECT metadata->>'failed', metadata->>'removed' FROM audit.audit_event
		WHERE event_type = 'identity.two_step_reset' AND resource_id = $1`, erin).Scan(&failed, &removed); err != nil || failed == "" || removed != "1" {
		t.Errorf("the stopped reset's audit event: failed %q, removed %q (%v)", failed, removed, err)
	}
	var erinTold int
	if err := db.QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE template_id = 'security_two_step_reset'
		AND channel = 'in_app' AND template_vars->>'subject' LIKE '%Erin%'`).Scan(&erinTold); err != nil || erinTold != 2 {
		t.Errorf("told of Erin's stopped reset: %d (%v), want Erin and Carl", erinTold, err)
	}
}
