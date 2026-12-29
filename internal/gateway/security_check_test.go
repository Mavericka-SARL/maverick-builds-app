package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
)

// The Security check page: a tenant's administrators see their tenant's
// checks, a platform administrator the installation's and any tenant's, and
// nobody else sees either.
func TestSecurityCheckPage(t *testing.T) {
	f := newDedicatedFixture(t, Deps{MCP: MCPConfig{Enabled: true}})
	acme, ws, actx := f.tenant(t, "Acme")
	other, ows, octx := f.tenant(t, "Other")
	f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	f.seed(t, actx, "dev", "dev@acme.test", "Dev", "developer", ws)
	f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	f.seed(t, octx, "olga", "olga@other.test", "Olga", "tenant_admin", ows)
	if _, err := f.reader.db.Exec(actx, `UPDATE identity."user" SET last_seen_at = now() - interval '100 days' WHERE keycloak_sub = 'bob'`); err != nil {
		t.Fatal(err)
	}
	f.broker.mu.Lock()
	f.broker.users["ann"].HasPassword, f.broker.users["ann"].OTP = true, true
	f.broker.users["dev"].HasPassword = true
	if f.broker.consents == nil {
		f.broker.consents = map[string][]map[string]any{}
	}
	chat := (MCPConfig{}).clients()[0]
	f.broker.consents["bob"] = []map[string]any{{"clientId": chat, "grantedClientScopes": []string{DefaultMCPWriteScope}}, {"clientId": "another-app"}}
	f.broker.consents["olga"] = []map[string]any{{"clientId": chat}}
	f.broker.mu.Unlock()

	page := func(c call, method, path string, body any, want int) (p securityCheckPage, by map[string]securitycheck.Check) {
		t.Helper()
		code, raw := do(t, f.srv, c, method, path, body)
		if code != want {
			t.Fatalf("%s %s as %s: %d %s, want %d", method, path, c.persona, code, raw, want)
		}
		_ = json.Unmarshal(raw, &p)
		by = map[string]securitycheck.Check{}
		for _, k := range p.Checks {
			by[k.Key] = k
		}
		return p, by
	}
	const path = "/api/admin/security-check"
	ann := call{persona: "ann", tenant: acme}

	p, by := page(ann, http.MethodGet, path, nil, http.StatusOK)
	if p.Scope != "tenant" || len(p.Checks) != 10 || by["data_ai"].Key == "" || by["webhooks"].Status != securitycheck.NotApplicable ||
		by["pen_test"].Status != securitycheck.Confirm {
		t.Fatalf("scope %s with %d checks, want the tenant's ten, no webhook, no penetration test recorded", p.Scope, len(p.Checks))
	}
	// Bob connected ChatGPT, and nobody chose which AI providers may have
	// the workspace's data.
	if c := by["data_ai"]; c.Status != securitycheck.Attention || !strings.Contains(fmt.Sprint(c.Items), "1 person through ChatGPT") {
		t.Errorf("data and AI: %+v", c)
	}
	if c := by["two_step"]; c.Status != securitycheck.Attention || len(c.Items) != 1 || !strings.Contains(c.Items[0].Label, "dev@acme.test") {
		t.Errorf("two-step sign-in: %+v, want Dev alone pointed out", c)
	}
	if c := by["inactive_accounts"]; c.Status != securitycheck.Attention || !strings.Contains(c.Items[0].Label, "bob@acme.test") {
		t.Errorf("inactive accounts: %+v, want Bob", c)
	}
	if c := by["access_review"]; c.Status != securitycheck.Confirm || c.ConfirmDays != 90 {
		t.Errorf("access review: %+v, want it to ask for a confirmation", c)
	}
	if c := by["integrations"]; len(c.Items) != 1 || !strings.Contains(c.Items[0].Detail, "1 person; it reads what they may see, and for 1 person changes") {
		t.Errorf("chat apps: %+v, want Bob's alone", c.Items)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "other.test") {
		t.Error("another tenant's people are on the page")
	}

	// Who may not.
	page(call{persona: "bob", tenant: acme}, http.MethodGet, path, nil, http.StatusForbidden)
	page(call{persona: "dev", tenant: acme}, http.MethodGet, path, nil, http.StatusForbidden)
	if code, raw := do(t, f.srv, call{persona: "ann", tenant: other}, http.MethodGet, path, nil); code == http.StatusOK {
		t.Errorf("Ann reads the other tenant's page: %s", raw)
	}

	// The platform administrator: the installation, and a tenant by name.
	p, by = page(f.pa, http.MethodGet, path, nil, http.StatusOK)
	// A test binary is no release: there is nothing to compare it with. No
	// backup has reported yet.
	if p.Scope != "installation" || len(p.Checks) != 13 || by["pen_test"].Status != securitycheck.Confirm || by["mail_relay"].Key == "" || by["sign_in_records"].Key == "" || by["outbound"].Status != securitycheck.Passed || by["exposure"].Status != securitycheck.NotApplicable || by["firewall"].Status != securitycheck.Confirm || by["encryption_keys"].Key == "" || by["key_backup"].Status != securitycheck.Confirm ||
		by["release"].Status != securitycheck.NotApplicable || by["backups"].Status != securitycheck.Attention || by["restore_test"].Status != securitycheck.Confirm {
		t.Errorf("installation: scope %s, %v", p.Scope, p.Checks)
	}
	// What the backup job writes after a run (pg-backup.sh, backup-report.sh).
	if _, err := f.control.Exec(f.ctx, `INSERT INTO platform.backup_report (job, ok, finished_at, detail, databases, bytes, encrypted, target, alerts) VALUES
		('backup', false, now() - interval '30 hours', 'stopped (exit 1) at: uploading backup-mavericks.dump', 0, 0, false, 'storage', false),
		('backup', true, now() - interval '3 hours', '3 dump(s) uploaded', 3, 2500000, true, 's3.eu-west-3.amazonaws.com', true)`); err != nil {
		t.Fatal(err)
	}
	// Encrypted, and nothing has opened them with their key: worth a look.
	if _, by = page(f.pa, http.MethodGet, path, nil, http.StatusOK); by["backups"].Status != securitycheck.Attention ||
		!strings.Contains(by["backups"].Found, "open with their private key") {
		t.Errorf("backups encrypted, never opened with the key: %+v", by["backups"])
	}
	// What backup-test.sh writes once it opened a run with the key.
	if _, err := f.control.Exec(f.ctx, `INSERT INTO platform.backup_report (job, ok, finished_at, detail, databases, bytes, encrypted) VALUES
		('restore_test', true, now() - interval '1 hour', 'run 20261228T030000Z: 3 dump(s) opened with the private key and read through', 3, 2500000, true)`); err != nil {
		t.Fatal(err)
	}
	if _, by = page(f.pa, http.MethodGet, path, nil, http.StatusOK); by["backups"].Status != securitycheck.Passed || len(by["backups"].Items) == 0 ||
		by["backups"].Items[0].Detail == "" || !strings.Contains(fmt.Sprint(by["backups"].Items), "opened with the private key") {
		t.Errorf("backups after a good run, opened with the key: %+v", by["backups"])
	}
	if p, _ = page(call{persona: "held-pa", tenant: acme}, http.MethodGet, path, nil, http.StatusOK); p.Scope != "tenant" {
		t.Errorf("a named tenant: scope %s", p.Scope)
	}

	// A person confirms, with the day it was done; it is kept and audited.
	review := path + "/access_review/confirm"
	day := func(ago int) string { return time.Now().UTC().AddDate(0, 0, -ago).Format(time.DateOnly) }
	_, by = page(ann, http.MethodPost, review, map[string]any{"on": day(3), "note": "Went through all three."}, http.StatusOK)
	if c := by["access_review"]; c.Status != securitycheck.Passed || c.Confirmation == nil || c.Confirmation.On != day(3) || c.Confirmation.Note == "" {
		t.Errorf("after confirming: %+v", c)
	}
	var audited int
	if err := f.reader.db.QueryRow(actx, `SELECT count(*) FROM audit.audit_event WHERE event_type = 'security_check.confirmed' AND resource_id = 'access_review'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audited %d times (%v), want once", audited, err)
	}
	if _, by = page(call{persona: "olga", tenant: other}, http.MethodGet, path, nil, http.StatusOK); by["access_review"].Status != securitycheck.Confirm {
		t.Error("Acme's confirmation counts for the other tenant")
	}
	for why, body := range map[string]map[string]any{"a day to come": {"on": day(-3)}, "too long ago": {"on": day(91)}, "no day": {"on": "last week"}, "a long note": {"note": strings.Repeat("x", 1001)}} {
		if code, _ := do(t, f.srv, ann, http.MethodPost, review, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", why, code)
		}
	}
	// Only what a person can answer is confirmed: a failed check is not.
	page(ann, http.MethodPost, path+"/inactive_accounts/confirm", map[string]any{}, http.StatusBadRequest)
	page(ann, http.MethodPost, path+"/key_backup/confirm", map[string]any{}, http.StatusBadRequest)
	page(call{persona: "bob", tenant: acme}, http.MethodPost, review, map[string]any{}, http.StatusForbidden)
	if _, err := f.reader.db.Exec(actx, `UPDATE platform.security_confirmation SET expires_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if _, by = page(ann, http.MethodGet, path, nil, http.StatusOK); by["access_review"].Status != securitycheck.Confirm {
		t.Error("an expired confirmation still counts")
	}
}

// Administrators hear once of a new administrator and of a new API token,
// also when the row was written past the gateway, and of a check that fails.
func TestSecurityWatchTellsAdministrators(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	ann := f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	db := f.reader.db.For(actx)
	s := SecurityWatchDeps{Control: f.control, Keycloak: f.broker.client()}.checker()
	look := func() {
		t.Helper()
		if err := s.watchTenant(f.ctx, db, acme, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	told := func(who, template string) (n int, subject string) {
		t.Helper()
		if err := db.QueryRow(f.ctx, `SELECT count(*), COALESCE(max(template_vars->>'subject'), '') FROM notification.notification
			WHERE recipient_user_id = $1::uuid AND template_id = $2 AND channel = 'in_app'`, who, template).Scan(&n, &subject); err != nil {
			t.Fatal(err)
		}
		return n, subject
	}
	// What is there at the first look is nobody's news.
	look()
	if n, _ := told(ann, securityRoleTemplate); n != 0 {
		t.Fatalf("told of %d roles at the first look", n)
	}

	// Straight into the database, as an intruder would.
	if _, err := db.Exec(f.ctx, `INSERT INTO identity.role_assignment (user_id, role, workspace_id) VALUES ($1::uuid, 'tenant_admin', $2::uuid)`, bob, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Exec(f.ctx, `INSERT INTO platform.api_token (keycloak_sub, name, token_hash, hint, access, expires_at)
		VALUES ('bob', E'loader\nfake line', 'x', 'mvx_', 'write', now() + interval '30 days')`); err != nil {
		t.Fatal(err)
	}
	look()
	look()
	if n, subject := told(ann, securityRoleTemplate); n != 1 || subject != "Bob Real is now an administrator" {
		t.Errorf("Ann was told %d times: %q, want once of Bob", n, subject)
	}
	if n, _ := told(bob, securityRoleTemplate); n != 0 {
		t.Error("Bob was told of his own new role")
	}
	if n, _ := told(ann, securityTokenTemplate); n != 1 {
		t.Errorf("Ann was told of the token %d times, want once", n)
	}
	if n, _ := told(bob, securityTokenTemplate); n != 1 {
		t.Errorf("the token's owner was told %d times, want once", n)
	}

	// Taken away and given again: news again.
	if _, err := db.Exec(f.ctx, `DELETE FROM identity.role_assignment WHERE user_id = $1::uuid AND role = 'tenant_admin'`, bob); err != nil {
		t.Fatal(err)
	}
	look()
	if _, err := db.Exec(f.ctx, `INSERT INTO identity.role_assignment (user_id, role, workspace_id) VALUES ($1::uuid, 'tenant_admin', $2::uuid)`, bob, ws); err != nil {
		t.Fatal(err)
	}
	look()
	if n, _ := told(ann, securityRoleTemplate); n != 2 {
		t.Errorf("Ann was told %d times after the role came back, want twice", n)
	}

	// A check that has just failed is told once; while it stays failed, no more.
	if _, err := db.Exec(f.ctx, `INSERT INTO identity.sso_provider (customer_id, alias, enabled, jit_provisioning, allowed_domains) VALUES ($1::uuid, 'mvx-acme', true, true, '{gmail.com}')`, acme); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := s.dailyChecks(f.ctx, db, acme, time.Now().Add(time.Duration(i+1)*25*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if n, subject := told(ann, securityFailedTemplate); n != 1 || !strings.Contains(subject, "Who can join") {
		t.Errorf("Ann was told of the failed check %d times: %q, want once", n, subject)
	}
}

// Only HTTPS that is not right fails the check; an address this server cannot
// reach may work for everybody else.
func TestSecurityProbeFailure(t *testing.T) {
	get := func(err error) error { return &url.Error{Op: "Get", URL: "https://app.acme.test/", Err: err} }
	for name, c := range map[string]struct {
		err   error
		wrong bool
	}{
		"an expired certificate":     {get(&tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}}), true},
		"another name's certificate": {get(&tls.CertificateVerificationError{Err: x509.HostnameError{Host: "app.acme.test", Certificate: &x509.Certificate{}}}), true},
		"no TLS at all":              {get(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), true},
		"no answer in time":          {get(os.ErrDeadlineExceeded), false},
		"an unknown name":            {get(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "app.acme.test"}}), false},
		"a closed door":              {get(&net.OpError{Op: "dial", Err: errors.New("connection refused")}), false},
	} {
		wrong, unreached := probeFailure(c.err)
		if (wrong != nil) != c.wrong || (unreached != nil) == c.wrong {
			t.Errorf("%s: wrong=%v unreached=%v", name, wrong, unreached)
		}
	}
}

// A network that swallows plain http costs the page one wait, not one a visit.
func TestSecurityProbeRemembersABlockedPort(t *testing.T) {
	now := time.Now()
	plainBlocked.Store("blocked.acme.test", now.Add(time.Hour))
	t.Cleanup(func() { plainBlocked.Delete("blocked.acme.test") })
	if !plainHTTPBlocked("blocked.acme.test", now) || plainHTTPBlocked("blocked.acme.test", now.Add(61*time.Minute)) || plainHTTPBlocked("app.acme.test", now) {
		t.Error("a blocked port is remembered for an hour, and for its own host alone")
	}
}
