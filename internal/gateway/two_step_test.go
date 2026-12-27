package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Two-step sign-in required: an administrator without it cannot require it;
// once required, a person who signs in with a password alone is refused
// everything but /api/me until they set it up, while an API token, a person
// signed in through another provider and another tenant's people go on. A
// platform administrator requires it of everyone.
func TestTwoStepSignInRequired(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	acme, ws, actx := f.tenant(t, "Acme")
	other, ows, octx := f.tenant(t, "Other")
	f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	bob := f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	f.seed(t, actx, "gus", "gus@acme.test", "Gus", "business_user", ws)
	f.seed(t, actx, "cat", "cat@acme.test", "Cat", "business_user", ws)
	f.seed(t, octx, "olga", "olga@other.test", "Olga", "tenant_admin", ows)
	f.broker.mu.Lock()
	for _, sub := range []string{"ann", "bob", "cat", "olga", "held-pa"} {
		f.broker.users[sub].HasPassword = true
	}
	f.broker.users["cat"].OTP = true // gus signs in through Google only: no password here
	f.broker.mu.Unlock()

	type policy struct {
		Scope                string                             `json:"scope"`
		RequireTwoStep       bool                               `json:"require_two_step"`
		InstallationRequires bool                               `json:"installation_requires"`
		WithoutTwoStep       []struct{ ID, Name, Email string } `json:"without_two_step"`
	}
	const path = "/api/admin/sign-in-policy"
	call_ := func(c call, method, p string, body any, want int) []byte {
		t.Helper()
		code, raw := do(t, f.srv, c, method, p, body)
		if code != want {
			t.Fatalf("%s %s as %s: %d %s, want %d", method, p, c.persona, code, raw, want)
		}
		return raw
	}
	read := func(raw []byte) (p policy) {
		t.Helper()
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ann := call{persona: "ann", tenant: acme}
	on := map[string]any{"require_two_step": true}
	tokenBody := call_(call{persona: "bob", tenant: acme}, http.MethodPost, "/api/me/api-tokens", map[string]any{"name": "loader", "access": "read"}, http.StatusOK)
	var made struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(tokenBody, &made); err != nil || made.Token == "" {
		t.Fatalf("token: %s", tokenBody)
	}

	// Ann has no two-step sign-in herself: she may not require it.
	if raw := call_(ann, http.MethodPut, path, on, http.StatusConflict); !strings.Contains(string(raw), "your own two-step sign-in first") {
		t.Errorf("refusal: %s", raw)
	}
	call_(call{persona: "bob", tenant: acme}, http.MethodPut, path, on, http.StatusForbidden)
	f.broker.mu.Lock()
	f.broker.users["ann"].OTP = true
	f.broker.mu.Unlock()
	p := read(call_(ann, http.MethodGet, path, nil, http.StatusOK))
	if p.Scope != "tenant" || p.RequireTwoStep || len(p.WithoutTwoStep) != 1 || p.WithoutTwoStep[0].ID != bob {
		t.Fatalf("before: %+v", p)
	}
	if p = read(call_(ann, http.MethodPut, path, on, http.StatusOK)); !p.RequireTwoStep {
		t.Fatalf("after: %+v", p)
	}

	me := func(persona, tenant string) (code int, required bool) {
		t.Helper()
		code, raw := do(t, f.srv, call{persona: persona, tenant: tenant}, http.MethodGet, "/api/me", nil)
		var m struct {
			TwoStepRequired bool `json:"two_step_required"`
		}
		_ = json.Unmarshal(raw, &m)
		return code, m.TwoStepRequired
	}
	// Bob: /api/me says so, everything else is refused with the code.
	if code, required := me("bob", acme); code != http.StatusOK || !required {
		t.Errorf("Bob's /api/me: %d, two_step_required %v", code, required)
	}
	code, raw := do(t, f.srv, call{persona: "bob", tenant: acme}, http.MethodGet, "/api/notifications", nil)
	if code != http.StatusForbidden || !strings.Contains(string(raw), `"code":"two_step_required"`) {
		t.Errorf("Bob's notifications: %d %s", code, raw)
	}
	// Cat has an authenticator app, Gus signs in through another provider,
	// Ann set hers up: all go on.
	for _, who := range []string{"cat", "gus", "ann"} {
		if code, required := me(who, acme); code != http.StatusOK || required {
			t.Errorf("%s's /api/me: %d, two_step_required %v", who, code, required)
		}
		if code, raw := do(t, f.srv, call{persona: who, tenant: acme}, http.MethodGet, "/api/notifications", nil); code != http.StatusOK {
			t.Errorf("%s's notifications: %d %s", who, code, raw)
		}
	}
	// Bob sets his up and comes back: /api/me asks again, and lets him in at
	// once, though the gate remembered him without it.
	f.broker.mu.Lock()
	f.broker.users["bob"].OTP = true
	f.broker.mu.Unlock()
	if code, required := me("bob", acme); code != http.StatusOK || required {
		t.Errorf("Bob's /api/me after setting it up: %d, two_step_required %v", code, required)
	}
	if code, raw := do(t, f.srv, call{persona: "bob", tenant: acme}, http.MethodGet, "/api/notifications", nil); code != http.StatusOK {
		t.Errorf("Bob's notifications after setting it up: %d %s", code, raw)
	}
	f.broker.mu.Lock()
	f.broker.users["bob"].OTP = false
	f.broker.mu.Unlock()
	// Another tenant's people are not bound by Acme's rule.
	if code, required := me("olga", other); code != http.StatusOK || required {
		t.Errorf("Olga: %d, %v", code, required)
	}

	// An API token is no sign-in: Bob's, made before, goes on.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, f.srv.URL+"/api/notifications", nil)
	req.Header.Set("Authorization", "Bearer "+made.Token)
	req.Header.Set("X-Tenant-Id", acme)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("an API token of a tenant that requires two-step sign-in: %d", resp.StatusCode)
	}

	// The platform administrator requires it of everyone: Olga now too.
	f.broker.mu.Lock()
	f.broker.users["held-pa"].OTP = true
	f.broker.mu.Unlock()
	if p = read(call_(f.pa, http.MethodPut, path, on, http.StatusOK)); p.Scope != "installation" || !p.RequireTwoStep {
		t.Fatalf("installation: %+v", p)
	}
	if code, required := me("olga", other); code != http.StatusOK || !required {
		t.Errorf("Olga after the installation's rule: %d, %v", code, required)
	}
	if p = read(call_(ann, http.MethodGet, path, nil, http.StatusOK)); !p.InstallationRequires {
		t.Errorf("Acme's page does not say the installation requires it: %+v", p)
	}
	call_(call{persona: "olga", tenant: other}, http.MethodGet, path, nil, http.StatusForbidden)
	// Both changes are in the audit log.
	var audited int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*) FROM audit.audit_event WHERE event_type = 'sign_in_policy.updated'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("installation change audited %d times (%v)", audited, err)
	}
	if err := f.reader.db.For(actx).QueryRow(f.ctx, `SELECT count(*) FROM audit.audit_event WHERE event_type = 'sign_in_policy.updated'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("Acme's change audited %d times (%v)", audited, err)
	}
}
