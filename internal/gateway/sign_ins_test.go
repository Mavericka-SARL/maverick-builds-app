package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// Sign-in records: the watch copies the realm's events once each, a tenant's
// administrators read their own people's and nobody else's, a platform
// administrator every account's, and five failures to one account within 15
// minutes tell the administrators and the person by e-mail, once an hour.
func TestSignInRecordsAndFailedSignInAlert(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	other, ows, octx := f.tenant(t, "Other")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	f.seed(t, octx, "olga", "olga@other.test", "Olga", "tenant_admin", ows)
	db := f.reader.db.For(actx)

	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	ev := func(id string, ago time.Duration, typ, sub, user, errText string) keycloak.Event {
		return keycloak.Event{ID: id, Time: ms(ago), Type: typ, ClientID: "mavericks-web", UserID: sub, IPAddress: "203.0.113.7", Error: errText, Details: map[string]string{"username": user}}
	}
	f.broker.mu.Lock()
	f.broker.eventsDenied = true
	f.broker.mu.Unlock()

	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	pull := func() {
		t.Helper()
		if err := s.pullSignIns(f.ctx, time.Now(), zerolog.Nop()); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Scope   string `json:"scope"`
		Records []struct {
			ID, Type, Name, Email, Username, Error string
			PersonID                               string `json:"person_id"`
		} `json:"records"`
		Next      string                `json:"next"`
		ReadError string                `json:"read_error"`
		People    []struct{ ID string } `json:"people"`
	}
	get := func(c call, path string, want int) page {
		t.Helper()
		code, raw := do(t, f.srv, c, http.MethodGet, path, nil)
		if code != want {
			t.Fatalf("GET %s as %s: %d %s, want %d", path, c.persona, code, raw, want)
		}
		var p page
		_ = json.Unmarshal(raw, &p)
		return p
	}
	annCall := call{persona: "ann", tenant: acme}

	// Without view-events the page says why it is empty.
	pull()
	if p := get(annCall, "/api/admin/sign-ins", http.StatusOK); !strings.Contains(p.ReadError, "403") || len(p.Records) != 0 {
		t.Fatalf("without view-events: %+v", p)
	}

	f.broker.mu.Lock()
	f.broker.eventsDenied = false
	f.broker.events = []keycloak.Event{
		ev("e1", 2*time.Hour, "LOGIN", "ann", "ann@acme.test", ""),
		ev("e2", time.Hour, "LOGIN", "olga", "olga@other.test", ""),
		ev("e3", 50*time.Minute, "LOGIN_ERROR", "", "nobody@acme.test", "user_not_found"),
		ev("e4", 40*time.Minute, "UPDATE_TOTP", "bob", "bob@acme.test", ""),
		{ID: "x", Time: ms(30 * time.Minute), Type: "CODE_TO_TOKEN", UserID: "bob"}, // not a sign-in record
	}
	for i := range 4 { // four failures: not yet an alert
		f.broker.events = append(f.broker.events, ev("f"+string(rune('a'+i)), time.Duration(10-i)*time.Minute, "LOGIN_ERROR", "bob", "bob@acme.test", "invalid_user_credentials"))
	}
	f.broker.mu.Unlock()
	pull()
	pull() // every replica copies; each event is kept once
	var kept int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*) FROM platform.sign_in_event`).Scan(&kept); err != nil || kept != 8 {
		t.Fatalf("kept %d events (%v), want 8", kept, err)
	}

	// Ann sees Acme's people's records, newest first, and not Olga's or the unknown name.
	p := get(annCall, "/api/admin/sign-ins", http.StatusOK)
	if p.Scope != "tenant" || p.ReadError != "" || len(p.Records) != 6 || p.Records[0].Type != "LOGIN_ERROR" || p.Records[5].ID != "e1" {
		t.Fatalf("Ann's page: %+v", p)
	}
	for _, r := range p.Records {
		if r.Email == "olga@other.test" || r.Username == "nobody@acme.test" {
			t.Fatalf("Ann sees another tenant's or an unknown account's record: %+v", r)
		}
	}
	if p.Records[0].PersonID != bob || p.Records[0].Name != "Bob Real" || p.Records[0].Error != "invalid_user_credentials" {
		t.Errorf("the newest record: %+v", p.Records[0])
	}
	if p := get(annCall, "/api/admin/sign-ins?person="+ann, http.StatusOK); len(p.Records) != 1 || p.Records[0].ID != "e1" {
		t.Errorf("Ann's own: %+v", p.Records)
	}
	if p := get(annCall, "/api/admin/sign-ins?failed=1", http.StatusOK); len(p.Records) != 4 {
		t.Errorf("failures only: %d records, want 4", len(p.Records))
	}
	// Pages: two and two and two.
	seen := map[string]bool{}
	for path, n := "/api/admin/sign-ins?limit=2", 0; ; n++ {
		p := get(annCall, path, http.StatusOK)
		for _, r := range p.Records {
			if seen[r.ID] {
				t.Fatalf("record %s on two pages", r.ID)
			}
			seen[r.ID] = true
		}
		if p.Next == "" {
			if n != 2 || len(seen) != 6 {
				t.Errorf("%d pages, %d records, want 3 pages of 6", n+1, len(seen))
			}
			break
		}
		path = "/api/admin/sign-ins?limit=2&before=" + p.Next
	}
	// Somebody else's person, a stranger, someone without the role.
	get(annCall, "/api/admin/sign-ins?person="+ann+"x", http.StatusNotFound)
	get(call{persona: "olga", tenant: acme}, "/api/admin/sign-ins", http.StatusForbidden)
	get(call{persona: "bob", tenant: acme}, "/api/admin/sign-ins", http.StatusForbidden)
	if p := get(call{persona: "olga", tenant: other}, "/api/admin/sign-ins", http.StatusOK); len(p.Records) != 1 || p.Records[0].ID != "e2" {
		t.Errorf("Olga's page: %+v", p.Records)
	}
	// The platform administrator: every account's, the unknown name too.
	if p := get(f.pa, "/api/admin/sign-ins", http.StatusOK); p.Scope != "installation" || len(p.Records) != 8 {
		t.Errorf("the installation's page: scope %s, %d records", p.Scope, len(p.Records))
	}

	// The alert: four failures are not news; the fifth is, once.
	look := func() {
		t.Helper()
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	told := func(who, channel string) (n int, subject string) {
		t.Helper()
		if err := db.QueryRow(f.ctx, `SELECT count(*), COALESCE(max(template_vars->>'subject'), '') FROM notification.notification
			WHERE recipient_user_id = $1::uuid AND template_id = $2 AND channel = $3::notification.channel`, who, securitySignInTemplate, channel).Scan(&n, &subject); err != nil {
			t.Fatal(err)
		}
		return n, subject
	}
	look()
	if n, _ := told(ann, "in_app"); n != 0 {
		t.Fatalf("told after four failures")
	}
	f.broker.mu.Lock()
	f.broker.events = append(f.broker.events, ev("f5", time.Minute, "LOGIN_ERROR", "bob", "bob@acme.test", "invalid_user_credentials"))
	f.broker.mu.Unlock()
	pull()
	look()
	look()
	if n, subject := told(ann, "in_app"); n != 1 || subject != "5 failed sign-ins to the account of Bob Real" {
		t.Errorf("Ann was told %d times: %q", n, subject)
	}
	if n, _ := told(bob, "in_app"); n != 1 {
		t.Errorf("Bob was told %d times, want once", n)
	}
	// By e-mail although Acme sends no e-mail notifications.
	for _, who := range []string{ann, bob} {
		var urgent int
		if err := db.QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE recipient_user_id = $1::uuid AND template_id = $2 AND channel = 'email' AND urgent`,
			who, securitySignInTemplate).Scan(&urgent); err != nil || urgent != 1 {
			t.Errorf("%d urgent e-mails to %s (%v), want 1", urgent, who, err)
		}
	}
	// An hour on, still failing: told again.
	if _, err := db.Exec(f.ctx, `UPDATE platform.security_seen SET seen_at = now() - interval '61 minutes' WHERE kind = 'sign_in_failures'`); err != nil {
		t.Fatal(err)
	}
	look()
	if n, _ := told(ann, "in_app"); n != 2 {
		t.Errorf("Ann was told %d times after the quiet hour, want twice", n)
	}
	// Olga's tenant has nothing to do with Bob.
	var olgaTold int
	if err := f.reader.db.For(octx).QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE template_id = $1`, securitySignInTemplate).Scan(&olgaTold); err != nil || olgaTold != 0 {
		t.Errorf("Other was told %d times (%v)", olgaTold, err)
	}
}

// A flood of failed sign-ins does not stop the copy (2026-12-27): more events
// inside the five minutes the copy used to read again than one pull takes
// held it there for good, and with it every alert. Now it moves forward, says
// on the Security check that it is behind, catches up, and a burst on a real
// account after the flood still reaches the workspace's administrators, whose
// workspace is woken for it although nobody uses it.
func TestSignInCopyGetsPastAFlood(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)

	now := time.Now()
	flood := 12000 // more than one pull's 20 pages of 500
	events := make([]keycloak.Event, 0, flood+failedSignInBurst)
	start := now.Add(-4 * time.Minute).UnixMilli()
	for i := range flood { // two minutes of guesses at a name nobody has
		events = append(events, keycloak.Event{ID: fmt.Sprintf("flood-%05d", i), Time: start + int64(i)*10, Type: "LOGIN_ERROR",
			ClientID: "mavericks-web", IPAddress: "198.51.100.9", Error: "user_not_found", Details: map[string]string{"username": "admin"}})
	}
	for i := range failedSignInBurst { // then Bob's password, after the flood
		events = append(events, keycloak.Event{ID: fmt.Sprintf("bob-%d", i), Time: now.Add(-time.Minute).UnixMilli() + int64(i), Type: "LOGIN_ERROR",
			ClientID: "mavericks-web", UserID: "bob", IPAddress: "198.51.100.9", Error: "invalid_user_credentials", Details: map[string]string{"username": "bob"}})
	}
	f.broker.mu.Lock()
	f.broker.events = events
	f.broker.mu.Unlock()

	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	copied := func() (n int) {
		t.Helper()
		if err := f.control.QueryRow(f.ctx, `SELECT count(*) FROM platform.sign_in_event`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	row := func() securitycheck.Check {
		t.Helper()
		return securitycheck.SignInRecords(s.signInCopy(f.ctx))
	}

	// A pull whose time is spent after its first page says it is behind;
	// the next goes on until it has caught up (2026-12-28: twenty pages a
	// minute fell behind any longer flood for as long as it lasted).
	s.pullFor = time.Nanosecond
	if err := s.pullSignIns(f.ctx, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if n := copied(); n < signInPageSize || n >= len(events)/2 {
		t.Fatalf("the first pull copied %d events, want its first page's %d (and the overlap's)", n, signInPageSize)
	}
	if c := row(); c.Status != securitycheck.Attention || !strings.Contains(c.Found, "behind") {
		t.Fatalf("while behind, the Security check says %s: %s", c.Status, c.Found)
	}
	s.pullFor = 0
	if err := s.pullSignIns(f.ctx, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if n := copied(); n != len(events) {
		t.Fatalf("after the second pull %d of %d events are copied: the flood holds the copy", n, len(events))
	}
	if c := row(); c.Status != securitycheck.Passed {
		t.Fatalf("caught up, the Security check says %s: %s", c.Status, c.Found)
	}

	// The installation's watch wakes Acme for Bob's burst, once an hour.
	var woken []string
	visited := map[string]time.Time{}
	visit := func(id string) { woken = append(woken, id) }
	if err := visitTenantsUnderAttempts(f.ctx, f.control, visit, visited, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := visitTenantsUnderAttempts(f.ctx, f.control, visit, visited, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(woken) != 1 || woken[0] != acme {
		t.Fatalf("woken: %v, want Acme (%s) once", woken, acme)
	}

	// Acme's watch, woken, tells Ann and Bob of the burst on Bob's account.
	if err := s.watchTenant(f.ctx, f.reader.db.For(actx), acme, time.Now()); err != nil {
		t.Fatal(err)
	}
	var told int
	if err := f.reader.db.For(actx).QueryRow(f.ctx, `SELECT count(*) FROM notification.notification WHERE template_id = $1 AND channel = 'in_app'`, securitySignInTemplate).Scan(&told); err != nil {
		t.Fatal(err)
	}
	if told != 2 {
		t.Fatalf("%d in-app alerts of Bob's failed sign-ins, want 2 (Ann, and Bob)", told)
	}
}
