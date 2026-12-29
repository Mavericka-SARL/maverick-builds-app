package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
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

// The alerts of 2026-12-28: an administrator's password changed or a second
// step added (Keycloak 26's pair told once, the older event alone after its
// wait, nobody told for a business user), and failed sign-ins spread over
// many addresses (the tenant's administrators and the platform's, once).
func TestSignInMethodAndSpreadAlerts(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	carl := f.seed(t, actx, "carl", "carl@acme.test", "Carl", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	var staff []string
	for i := range 12 {
		staff = append(staff, fmt.Sprintf("s%d", i))
		f.seed(t, actx, staff[i], staff[i]+"@acme.test", fmt.Sprintf("S%d", i), "business_user", ws)
	}
	db := f.reader.db.For(actx)
	now := time.Now()
	ev := func(id string, ago time.Duration, typ, sub, ip, kind string) keycloak.Event {
		d := map[string]string{"username": sub}
		if kind != "" {
			d["credential_type"] = kind
		}
		return keycloak.Event{ID: id, Time: now.Add(-ago).UnixMilli(), Type: typ, ClientID: "mavericks-web", UserID: sub, IPAddress: ip, Details: d}
	}
	events := []keycloak.Event{
		// Carl sets up an app: Keycloak 26 writes both at once.
		ev("carl-app-old", 3*time.Minute, "UPDATE_TOTP", "carl", "203.0.113.5", "otp"),
		ev("carl-app", 3*time.Minute, "UPDATE_CREDENTIAL", "carl", "203.0.113.5", "otp"),
		ev("carl-passkey", 2*time.Minute, "UPDATE_CREDENTIAL", "carl", "203.0.113.5", "webauthn-passwordless"),
		// Ann's password, by the older event alone: told once it has waited.
		ev("ann-password", 4*time.Minute, "UPDATE_PASSWORD", "ann", "192.0.2.7", ""),
		// Bob is no administrator.
		ev("bob-passkey", time.Minute, "UPDATE_CREDENTIAL", "bob", "203.0.113.9", "webauthn-passwordless"),
	}
	// Thirty-six failures at twelve accounts, three each, every one from an
	// address of its own: under each account's and each address's alert.
	var spread []keycloak.Event
	for i := range 36 {
		spread = append(spread, ev(fmt.Sprintf("spread-%d", i), time.Duration(i)*5*time.Second, "LOGIN_ERROR", staff[i%12], fmt.Sprintf("198.51.100.%d", 1+i), ""))
	}
	// Each wakes Acme, its database asleep while nobody uses it: once each.
	var woken []string
	visited := map[string]time.Time{}
	for _, batch := range [][]keycloak.Event{spread, events} {
		if err := keepSignIns(f.ctx, f.control, batch); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := visitTenantsUnderAttempts(f.ctx, f.control, func(id string) { woken = append(woken, id) }, visited, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(woken) != 2 || woken[0] != acme || woken[1] != acme {
		t.Fatalf("woken: %v, want Acme (%s) for the spread, then for the methods", woken, acme)
	}
	var kind string
	if err := f.control.QueryRow(f.ctx, `SELECT credential_type FROM platform.sign_in_event WHERE id = 'carl-passkey'`).Scan(&kind); err != nil || kind != "webauthn-passwordless" {
		t.Fatalf("credential_type kept as %q (%v)", kind, err)
	}
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	told := func(template string) map[string][]string {
		t.Helper()
		out := map[string][]string{}
		rows, err := db.Query(f.ctx, `SELECT recipient_user_id::text, template_vars->>'subject' FROM notification.notification
			WHERE template_id = $1 AND channel = 'in_app' ORDER BY created_at, id`, template)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, subject string
			_ = rows.Scan(&id, &subject)
			out[id] = append(out[id], subject)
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
	if got := told(securityMethodTemplate); len(got[ann]) != 2 || len(got[carl]) != 2 || len(got[bob]) != 0 {
		t.Errorf("first look: told %v, want Ann and Carl Carl's app and passkey (Ann's lone event waits for its pair)", got)
	}
	if _, err := f.control.Exec(f.ctx, `UPDATE platform.sign_in_event SET copied_at = now() - interval '5 minutes' WHERE id = 'ann-password'`); err != nil {
		t.Fatal(err)
	}
	watch()
	watch() // each is told once
	got := told(securityMethodTemplate)
	if len(got[ann]) != 3 || len(got[carl]) != 3 || len(got[bob]) != 0 {
		t.Fatalf("told %v, want Ann and Carl three each, Bob none", got)
	}
	want := []string{"An authenticator app was added to an administrator's account: Carl",
		"A passkey was added to an administrator's account: Carl", "An administrator's password was changed: Ann"}
	for i, w := range want {
		if !strings.HasPrefix(got[ann][i], w) {
			t.Errorf("subject %d: %q, want %q", i, got[ann][i], w)
		}
	}
	if got := told(securitySpreadTemplate); len(got[ann]) != 1 || len(got[carl]) != 1 || len(got[bob]) != 0 {
		t.Errorf("spread: told %v, want Ann and Carl once", got)
	}
	if got := told(securityAddressTemplate); len(got) != 0 {
		t.Errorf("no address tried five accounts, yet told %v", got)
	}
	if got := told(securitySignInTemplate); len(got) != 0 {
		t.Errorf("no account had five failures, yet told %v", got)
	}
	for range 2 {
		if err := tellInstallationSpreadAttempts(f.ctx, f.control, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var platform, people int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*), count(DISTINCT recipient_user_id) FROM notification.notification
		WHERE template_id = $1 AND channel = 'in_app'`, securitySpreadTemplate).Scan(&platform, &people); err != nil || platform < 1 || platform != people {
		t.Errorf("the platform administrators were told %d times for %d people (%v), want once each", platform, people, err)
	}
}

// spreadOf: many addresses at many accounts is a spread; one address doing
// the same is the address alert's, and fewer failures or accounts nothing.
func TestSpreadOf(t *testing.T) {
	now := time.Now()
	fails := func(n, accounts int, visitor func(int) string) []signInFailure {
		var fs []signInFailure
		for i := range n {
			fs = append(fs, signInFailure{account: fmt.Sprintf("a%d", i%accounts), visitor: visitor(i), at: now.Add(time.Duration(i-n) * 10 * time.Second), recent: true})
		}
		return fs
	}
	each := func(i int) string { return fmt.Sprintf("192.0.2.%d", i) }
	one := func(int) string { return "192.0.2.1" }
	for _, c := range []struct {
		name               string
		fs                 []signInFailure
		ok                 bool
		failures, visitors int
	}{
		{"36 at 12 accounts from 36 addresses", fails(36, 12, each), true, 36, 36},
		{"the same from one address", fails(36, 12, one), false, 0, 0},
		{"29 failures", fails(29, 12, each), false, 0, 0},
		{"30 failures at 9 accounts", fails(30, 9, each), false, 0, 0},
		{"30 at 10 accounts", fails(30, 10, each), true, 30, 30},
	} {
		b, visitors, ok := spreadOf(c.fs, addressAccountsTenant, false)
		if ok != c.ok || (ok && (b.n != c.failures || visitors != c.visitors)) {
			t.Errorf("%s: ok %v, %d failures from %d addresses; want %v, %d, %d", c.name, ok, b.n, visitors, c.ok, c.failures, c.visitors)
		}
	}
}
