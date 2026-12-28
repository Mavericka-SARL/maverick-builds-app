package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// toldIn counts the in-app notes of template in db, by recipient, whose
// subject holds about ("" any).
func toldIn(t *testing.T, ctx context.Context, db *pgxpool.Pool, template, about string) map[string]int {
	t.Helper()
	out := map[string]int{}
	rows, err := db.Query(ctx, `SELECT recipient_user_id::text FROM notification.notification
		WHERE template_id = $1 AND channel = 'in_app' AND template_vars->>'subject' LIKE '%' || $2 || '%'`, template, about)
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

func failedAt(id string, at time.Time, sub, user, ip string) keycloak.Event {
	return keycloak.Event{ID: id, Time: at.UnixMilli(), Type: "LOGIN_ERROR", ClientID: "mavericks-web", UserID: sub, IPAddress: ip,
		Error: "invalid_user_credentials", Details: map[string]string{"username": user}}
}

// Sign-in records that reach the table late still tell (2026-12-28): a burst
// of failures three hours old, copied now (the copy was behind), reaches the
// administrators, where one copied in its time, and told then, is not told
// again. An address trying many of a quiet workspace's accounts wakes it.
func TestAlertsFindLateSignInRecords(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	f.seed(t, actx, "cid", "cid@acme.test", "Cid", "business_user", ws)
	quiet, qws, qctx := f.tenant(t, "Quiet")
	f.seed(t, qctx, "qa", "qa@quiet.test", "Qa", "tenant_admin", qws)
	for i := range 4 {
		f.seed(t, qctx, fmt.Sprintf("q%d", i), fmt.Sprintf("q%d@quiet.test", i), fmt.Sprintf("Q%d", i), "business_user", qws)
	}
	db := f.reader.db.For(actx)
	now := time.Now()

	// Cid's burst, copied in its time three hours ago: already told then.
	var inTime []keycloak.Event
	for i := range failedSignInBurst {
		inTime = append(inTime, failedAt(fmt.Sprintf("cid-%d", i), now.Add(-3*time.Hour+time.Duration(i)*time.Second), "cid", "cid", "198.51.100.4"))
	}
	if err := keepSignIns(f.ctx, f.control, inTime); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Exec(f.ctx, `UPDATE platform.sign_in_event SET copied_at = at`); err != nil {
		t.Fatal(err)
	}
	// Bob's, as old, copied only now.
	var late []keycloak.Event
	for i := range failedSignInBurst {
		late = append(late, failedAt(fmt.Sprintf("bob-%d", i), now.Add(-3*time.Hour+time.Duration(i)*time.Second), "bob", "bob", "198.51.100.5"))
	}
	// One guess at each of Quiet's five accounts, two hours ago, copied now.
	for i, sub := range []string{"qa", "q0", "q1", "q2", "q3"} {
		late = append(late, failedAt(fmt.Sprintf("spray-%d", i), now.Add(-2*time.Hour+time.Duration(i)*time.Second), sub, sub, "198.51.100.9"))
	}
	if err := keepSignIns(f.ctx, f.control, late); err != nil {
		t.Fatal(err)
	}

	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	for range 2 {
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got := toldIn(t, f.ctx, db, securitySignInTemplate, "Bob"); got[ann] != 1 || got[bob] != 1 || len(got) != 2 {
		t.Errorf("Bob's late burst: told %v, want Ann and Bob once", got)
	}
	if got := toldIn(t, f.ctx, db, securitySignInTemplate, "Cid"); len(got) != 0 {
		t.Errorf("Cid's burst, copied and told in its time, was told again: %v", got)
	}

	// Quiet has no account with five failures, only one address at five of
	// its accounts: woken for that, once.
	var woken []string
	visited := map[string]time.Time{}
	for range 2 {
		if err := visitTenantsUnderAttempts(f.ctx, f.control, func(id string) { woken = append(woken, id) }, visited, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	quietWoken := 0
	for _, id := range woken {
		if id == quiet {
			quietWoken++
		}
	}
	if quietWoken != 1 {
		t.Fatalf("woken %v: want Quiet (%s) once, for the address at its accounts", woken, quiet)
	}
	qdb := f.reader.db.For(qctx)
	if err := s.watchTenant(f.ctx, qdb, quiet, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := toldIn(t, f.ctx, qdb, securityAddressTemplate, ""); len(got) != 1 {
		t.Errorf("Quiet's administrator of the address at five accounts: told %v, want Qa once", got)
	}
}

// An IPv6 visitor is its /64 block, in the alerts as in the limits
// (2026-12-28): five accounts tried from five addresses of one block tell
// the administrators, naming the block; five blocks do not.
func TestIPv6BlockIsOneVisitor(t *testing.T) {
	for in, want := range map[string]string{
		"2001:db8:7:7::1": "2001:db8:7:7::/64", "2001:db8:7:7:ffff:1:2:3": "2001:db8:7:7::/64",
		"203.0.113.9": "203.0.113.9", "::ffff:203.0.113.9": "203.0.113.9", " not an address ": "not an address",
	} {
		if got := visitorOf(in); got != want {
			t.Errorf("visitorOf(%q) = %q, want %q", in, got, want)
		}
	}
	l := discoverLimiter{rate: 1.0 / 60, burst: 2}
	for i, c := range []struct {
		ip   string
		want bool
	}{{"2001:db8:1:2::1", true}, {"2001:db8:1:2::2", true}, {"2001:db8:1:2:ffff::9", false}, {"2001:db8:1:3::1", true}, {"203.0.113.1", true}} {
		if got := l.allow(c.ip); got != c.want {
			t.Errorf("%d: allow(%s) = %v, want %v: one budget per /64", i, c.ip, got, c.want)
		}
	}

	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	subs := []string{"p0", "p1", "p2", "p3", "p4"}
	for i, sub := range subs {
		f.seed(t, actx, sub, sub+"@acme.test", fmt.Sprintf("P%d", i), "business_user", ws)
	}
	now := time.Now()
	var events []keycloak.Event
	for i, sub := range subs {
		events = append(events,
			failedAt(fmt.Sprintf("block-%d", i), now.Add(-time.Minute), sub, sub, fmt.Sprintf("2001:db8:7:7::%d", i+1)),
			failedAt(fmt.Sprintf("spread-%d", i), now.Add(-time.Minute), sub, sub, fmt.Sprintf("2001:db8:%d::1", 100+i)))
	}
	if err := keepSignIns(f.ctx, f.control, events); err != nil {
		t.Fatal(err)
	}
	db := f.reader.db.For(actx)
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := toldIn(t, f.ctx, db, securityAddressTemplate, ""); got[ann] != 1 || len(got) != 1 {
		t.Fatalf("five addresses of one /64 at five accounts: told %v, want Ann once (five /64s: nothing)", got)
	}
	var message string
	if err := db.QueryRow(f.ctx, `SELECT template_vars->>'message' FROM notification.notification WHERE template_id = $1 AND channel = 'in_app'`, securityAddressTemplate).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "block 2001:db8:7:7::/64") {
		t.Errorf("the alert does not name the block: %s", message)
	}
}

// One alert for each removal (2026-12-28): Keycloak 26 writes REMOVE_TOTP and
// REMOVE_CREDENTIAL for an authenticator app, REMOVE_CREDENTIAL alone for a
// passkey, and a realm made before this release did not record the latter;
// the Security check says so.
func TestSecondStepRemovalToldOnce(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	carl := f.seed(t, actx, "carl", "carl@acme.test", "Carl", "tenant_admin", ws)
	dora := f.seed(t, actx, "dora", "dora@acme.test", "Dora", "tenant_admin", ws)
	eve := f.seed(t, actx, "eve", "eve@acme.test", "Eve", "tenant_admin", ws)
	now := time.Now()
	ev := func(id string, at time.Time, typ, sub string) keycloak.Event {
		return keycloak.Event{ID: id, Time: at.UnixMilli(), Type: typ, ClientID: "account-console", UserID: sub, IPAddress: "203.0.113.5"}
	}
	app := now.Add(-time.Minute)
	if err := keepSignIns(f.ctx, f.control, []keycloak.Event{
		ev("carl-totp", app, "REMOVE_TOTP", "carl"), ev("carl-cred", app.Add(3*time.Millisecond), "REMOVE_CREDENTIAL", "carl"), // an app
		ev("dora-passkey", app, "REMOVE_CREDENTIAL", "dora"), // a passkey
		ev("eve-totp", app, "REMOVE_TOTP", "eve"),            // an app, from a realm recording only the old kind
	}); err != nil {
		t.Fatal(err)
	}
	db := f.reader.db.For(actx)
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	watch := func() {
		t.Helper()
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	watch()
	watch()
	if got := toldIn(t, f.ctx, db, securitySecondStepTemplate, "Carl"); got[ann] != 1 || got[carl] != 1 || got[dora] != 1 || got[eve] != 1 {
		t.Errorf("Carl's app, two events: told %v, want each administrator once", got)
	}
	if got := toldIn(t, f.ctx, db, securitySecondStepTemplate, "Dora"); got[ann] != 1 || got[dora] != 1 {
		t.Errorf("Dora's passkey: told %v, want once each", got)
	}
	if got := toldIn(t, f.ctx, db, securitySecondStepTemplate, "Eve"); len(got) != 0 {
		t.Errorf("Eve's REMOVE_TOTP was told before its pair had the time to come: %v", got)
	}
	if _, err := f.control.Exec(f.ctx, `UPDATE platform.sign_in_event SET copied_at = now() - interval '1 minute' WHERE id = 'eve-totp'`); err != nil {
		t.Fatal(err)
	}
	watch()
	watch()
	if got := toldIn(t, f.ctx, db, securitySecondStepTemplate, "Eve"); got[ann] != 1 || got[eve] != 1 {
		t.Errorf("Eve's app, alone: told %v, want once each", got)
	}

	// A realm from before this release does not record a passkey removed.
	if c := securitycheck.SignInRecords(s.signInCopy(f.ctx)); len(s.signInCopy(f.ctx).Unrecorded) != 0 {
		t.Fatalf("the realm records every kind, but the check says %s: %s", c.Status, c.Found)
	}
	f.broker.mu.Lock()
	f.broker.eventTypes = []string{"LOGIN", "LOGIN_ERROR", "LOGOUT", "SEND_RESET_PASSWORD", "RESET_PASSWORD", "RESET_PASSWORD_ERROR",
		"UPDATE_PASSWORD", "UPDATE_PASSWORD_ERROR", "UPDATE_TOTP", "REMOVE_TOTP"}
	f.broker.mu.Unlock()
	copyNow := s.signInCopy(f.ctx)
	copyNow.ReadAt = time.Now() // as after a pull
	if c := securitycheck.SignInRecords(copyNow); c.Status != securitycheck.Attention || !strings.Contains(c.Found, "REMOVE_CREDENTIAL") || !strings.Contains(c.Fix, "setup.sh keycloak") {
		t.Fatalf("a realm without REMOVE_CREDENTIAL: %s: %s / %s", c.Status, c.Found, c.Fix)
	}
}

// A second step removed with the server's command reaches the person's
// workspace's audit log, and its administrators, the person and the platform
// administrators are told once (2026-12-28); a reset stopped part of the way
// too. The workspace is woken for it.
func TestServerTwoStepResetIsRecordedAndTold(t *testing.T) {
	f := newDedicatedFixture(t, Deps{License: enterpriseManager(t)})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	carl := f.seed(t, actx, "carl", "carl@acme.test", "Carl", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	if err := RecordServerTwoStepReset(f.ctx, f.control, "bob", "bob@acme.test", 2, nil); err != nil {
		t.Fatal(err)
	}
	if err := RecordServerTwoStepReset(f.ctx, f.control, "carl", "carl@acme.test", 1, fmt.Errorf("the identity provider refused")); err != nil {
		t.Fatal(err)
	}

	var woken []string
	visited := map[string]time.Time{}
	for range 2 {
		if err := visitTenantsUnderAttempts(f.ctx, f.control, func(id string) { woken = append(woken, id) }, visited, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if len(woken) != 1 || woken[0] != acme {
		t.Fatalf("woken %v, want Acme once", woken)
	}
	db := f.reader.db.For(actx)
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	for range 2 {
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var audited int
	var failed string
	if err := db.QueryRow(f.ctx, `SELECT count(*), COALESCE(max(metadata->>'failed'), '') FROM audit.audit_event
		WHERE event_type = 'identity.two_step_reset' AND actor_user_id IS NULL AND actor_role = 'server'`).Scan(&audited, &failed); err != nil {
		t.Fatal(err)
	}
	if audited != 2 || failed == "" {
		t.Fatalf("audit events of the server's resets: %d (failed %q), want Bob's and Carl's stopped one", audited, failed)
	}
	if got := toldIn(t, f.ctx, db, securityTwoStepResetTemplate, "Bob"); got[ann] != 1 || got[carl] != 1 || got[bob] != 1 {
		t.Errorf("Bob's reset on the server: told %v, want Ann, Carl and Bob once", got)
	}
	if got := toldIn(t, f.ctx, db, securityTwoStepResetTemplate, "Carl"); got[ann] != 1 || got[carl] != 1 {
		t.Errorf("Carl's reset on the server: told %v, want Ann and Carl once", got)
	}
	// In Acme's audit log, for its administrators.
	code, body := do(t, f.srv, call{persona: "ann", tenant: acme}, http.MethodGet, "/api/admin/audit/export?format=jsonl&event_type=identity.two_step_reset", nil)
	if code != http.StatusOK || strings.Count(string(body), "identity.two_step_reset") != 2 || !strings.Contains(string(body), bob) {
		t.Fatalf("Acme's audit log: %d %s", code, body)
	}
	// The platform administrators, once each reset.
	for range 2 {
		if err := tellInstallationServerResets(f.ctx, f.control, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var platform, people int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*), count(DISTINCT recipient_user_id) FROM notification.notification
		WHERE template_id = $1 AND channel = 'in_app'`, securityTwoStepResetTemplate).Scan(&platform, &people); err != nil {
		t.Fatal(err)
	}
	if platform == 0 || platform != 2*people {
		t.Errorf("the platform administrators: %d notes for %d people, want the two resets once each", platform, people)
	}
}

// The installation's list of where it sends data names the workspaces'
// webhooks (2026-12-28).
func TestOutboundListsWebhooks(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	// A workspace in the control database, as every workspace is with one
	// shared database.
	var shared string
	if err := f.control.QueryRow(f.ctx, `INSERT INTO core.customer (name) VALUES ('Shared Co') RETURNING id::text`).Scan(&shared); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Exec(f.ctx, `INSERT INTO notification.settings (customer_id, webhook_enabled, webhook_url)
		VALUES ($1::uuid, true, 'https://hooks.example.test/acme?t=1')`, shared); err != nil {
		t.Fatal(err)
	}
	s := SecurityWatchDeps{Control: f.control}.checker()
	dests, _ := s.outbound(f.ctx, securitycheck.Backups{})
	found := false
	for _, d := range dests {
		if d.Host == "hooks.example.test" && strings.Contains(d.What, "1 workspace") && strings.Contains(d.What, "webhook") {
			found = true
		}
		if strings.Contains(d.Host, "?") || strings.Contains(d.Host, "/") {
			t.Errorf("a webhook's path or query is shown: %q", d.Host)
		}
	}
	if !found {
		t.Fatalf("the webhook is not listed: %+v", dests)
	}
}
