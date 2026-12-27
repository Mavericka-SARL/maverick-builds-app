package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// The alerts of 2026-12-27: one address trying many accounts (the tenant's,
// and across the installation), an administrator's second step removed, an
// administrator from a new network (Enterprise only), and failed checks by
// e-mail where the administrators asked for it.
func TestSecurityAlerts(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	carl := f.seed(t, actx, "carl", "carl@acme.test", "Carl", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	for i := range 4 {
		f.seed(t, actx, fmt.Sprintf("p%d", i), fmt.Sprintf("p%d@acme.test", i), fmt.Sprintf("P%d", i), "business_user", ws)
	}
	db := f.reader.db.For(actx)
	now := time.Now()
	ev := func(id string, ago time.Duration, typ, sub, user, ip string) keycloak.Event {
		return keycloak.Event{ID: id, Time: now.Add(-ago).UnixMilli(), Type: typ, ClientID: "mavericks-web", UserID: sub, IPAddress: ip, Details: map[string]string{"username": user}}
	}
	var events []keycloak.Event
	for i, sub := range []string{"bob", "p0", "p1", "p2", "p3"} { // one guess each at five of Acme's accounts
		events = append(events, ev(fmt.Sprintf("spray-%d", i), time.Minute, "LOGIN_ERROR", sub, sub, "198.51.100.9"))
	}
	for i := range 5 { // and at five names nobody has: ten names across the installation
		events = append(events, ev(fmt.Sprintf("nobody-%d", i), time.Minute, "LOGIN_ERROR", "", fmt.Sprintf("x%d", i), "198.51.100.9"))
	}
	events = append(events,
		ev("carl-otp", 2*time.Minute, "REMOVE_CREDENTIAL", "carl", "carl", "203.0.113.5"),
		ev("bob-otp", 2*time.Minute, "REMOVE_CREDENTIAL", "bob", "bob", "203.0.113.5"), // not an administrator
		ev("ann-home", 48*time.Hour, "LOGIN", "ann", "ann", "203.0.113.5"),
		ev("ann-home-again", 5*time.Minute, "LOGIN", "ann", "ann", "203.0.113.77"), // the same /24
		ev("ann-away", 3*time.Minute, "LOGIN", "ann", "ann", "192.0.2.44"),
		ev("carl-first", 4*time.Minute, "LOGIN", "carl", "carl", "192.0.2.80"), // nothing to compare with
	)
	if err := keepSignIns(f.ctx, f.control, events); err != nil {
		t.Fatal(err)
	}
	enterprise := false
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client(), NewNetworkAlerts: func() bool { return enterprise }}.checker()
	told := func(template string) map[string]int {
		t.Helper()
		out := map[string]int{}
		rows, err := db.Query(f.ctx, `SELECT recipient_user_id::text FROM notification.notification WHERE template_id = $1 AND channel = 'in_app'`, template)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			out[id]++
		}
		return out
	}
	watch := func() {
		t.Helper()
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	watch()
	watch() // each is told once
	if got := told(securityAddressTemplate); got[ann] != 1 || got[carl] != 1 || got[bob] != 0 {
		t.Errorf("one address at five accounts: told %v, want Ann and Carl once", got)
	}
	if got := told(securitySecondStepTemplate); got[ann] != 1 || got[carl] != 1 || len(got) != 2 {
		t.Errorf("Carl's second step removed: told %v, want Ann and Carl once (not for Bob, no administrator)", got)
	}
	if got := told(securityNewNetworkTemplate); len(got) != 0 {
		t.Errorf("without Enterprise, no new network alert: %v", got)
	}
	enterprise = true
	watch()
	watch()
	if got := told(securityNewNetworkTemplate); got[ann] != 1 || got[carl] != 1 || len(got) != 2 {
		t.Errorf("Ann from a new network: told %v, want Ann and Carl once (not for the same /24, not for Carl's first)", got)
	}

	// Across the installation: the platform administrators, once.
	for range 2 {
		if err := tellInstallationAddressAttempts(f.ctx, f.control, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var platform int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE template_id = $1 AND channel = 'in_app'`, securityAddressTemplate).Scan(&platform); err != nil || platform < 1 {
		t.Fatalf("the platform administrators were told %d times (%v), want once each", platform, err)
	}
	var again int
	_ = f.control.QueryRow(f.ctx, `SELECT count(DISTINCT recipient_user_id) FROM notification.notification WHERE template_id = $1 AND channel = 'in_app'`, securityAddressTemplate).Scan(&again)
	if again != platform {
		t.Errorf("a platform administrator was told twice: %d notes for %d people", platform, again)
	}

	// Failed checks by e-mail: off until asked; then urgent, whatever e-mail the tenant chose.
	asAnn := call{persona: "ann", tenant: acme}
	put := func(on bool) securityAlertSettings {
		t.Helper()
		code, raw := do(t, f.srv, asAnn, http.MethodPut, "/api/admin/security-alerts", map[string]bool{"failed_checks_by_email": on})
		var out securityAlertSettings
		if code != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("PUT: %d %s", code, raw)
		}
		return out
	}
	if code, raw := do(t, f.srv, asAnn, http.MethodGet, "/api/admin/security-alerts", nil); code != http.StatusOK || string(raw) == "" {
		t.Fatalf("GET: %d %s", code, raw)
	}
	if got := put(true); !got.FailedChecksByEmail || got.Scope != "tenant" {
		t.Fatalf("after PUT true: %+v", got)
	}
	if err := keepSecurityResults(f.ctx, db, acme, []securitycheck.Check{{Key: "test_check", Title: "A test", Status: securitycheck.Failed, Found: "x"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var mailed int
	if err := db.QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE template_id = $1 AND channel = 'email' AND urgent`, securityFailedTemplate).Scan(&mailed); err != nil || mailed != 2 {
		t.Errorf("failed check e-mailed to %d (%v), want Ann and Carl", mailed, err)
	}
}
