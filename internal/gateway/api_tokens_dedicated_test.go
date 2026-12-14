package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// With a database per tenant, a token is resolved to its person before the
// request is routed: a token made by someone in tenant A is served in A, and
// naming tenant B does not take it there.
func TestAPITokenIsServedInItsOwnersTenant(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	a, wsA, ctxA := f.tenant(t, "Token A")
	b, _, _ := f.tenant(t, "Token B")
	f.seed(t, ctxA, "ana-sub", "ana@a.test", "Ana", "tenant_admin", wsA)

	code, body := do(t, f.srv, call{persona: "ana-sub"}, http.MethodPost, "/api/me/api-tokens", map[string]any{"name": "loader", "access": "read"})
	var made struct {
		Token string `json:"token"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &made) != nil || made.Token == "" {
		t.Fatalf("create: %d %s", code, body)
	}
	var held int
	if err := f.control.QueryRow(f.ctx, `SELECT count(*) FROM platform.api_token WHERE keycloak_sub = 'ana-sub'`).Scan(&held); err != nil || held != 1 {
		t.Fatalf("the control plane holds %d of Ana's tokens (%v), want 1", held, err)
	}

	me := func(tenant string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, f.srv.URL+"/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+made.Token)
		if tenant != "" {
			req.Header.Set("X-Tenant-Id", tenant)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}
	if code, out := me(""); code != http.StatusOK || out["email"] != "ana@a.test" || out["customer_id"] != a {
		t.Fatalf("GET /api/me with Ana's token: %d %v, want Ana in tenant %s", code, out, a)
	}
	if code, out := me(b); code == http.StatusOK && out["customer_id"] == b {
		t.Errorf("Ana's token naming tenant %s was served there: %v", b, out)
	}
}

// A tenant administrator sees a person's API tokens and stops one in their
// own tenant (O140). The person belongs to two tenants, each with its own
// database: the token stops working in the administrator's tenant, keeps
// working in the other, and the person still holds it. Whoever may disable
// an account may do both: a developer may for a business user, not for the
// tenant admin.
func TestAdministratorStopsAPersonsTokenInTheirTenant(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	a, wsA, ctxA := f.tenant(t, "Admin A")
	b, wsB, ctxB := f.tenant(t, "Other B")
	pat := f.seed(t, ctxA, "pat-sub", "pat@both.test", "Pat", "business_user", wsA)
	f.seed(t, ctxB, "pat-sub", "pat@both.test", "Pat", "business_user", wsB)
	ta := f.seed(t, ctxA, "ta-sub", "ta@a.test", "Tia", "tenant_admin", wsA)
	dev := f.seed(t, ctxA, "dev-sub", "dev@a.test", "Dev", "developer", wsA)

	code, body := do(t, f.srv, call{persona: "pat-sub", tenant: a}, http.MethodPost, "/api/me/api-tokens", map[string]any{"name": "loader", "access": "read"})
	var made struct {
		Token    string `json:"token"`
		APIToken struct {
			ID string `json:"id"`
		} `json:"api_token"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &made) != nil || made.Token == "" {
		t.Fatalf("create: %d %s", code, body)
	}
	me := func(tenant string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, f.srv.URL+"/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+made.Token)
		if tenant != "" {
			req.Header.Set("X-Tenant-Id", tenant)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}
	for _, tenant := range []string{a, b} {
		if code, out := me(tenant); code != http.StatusOK || out["customer_id"] != tenant {
			t.Fatalf("before: the token in %s: %d %v", tenant, code, out)
		}
	}
	type listed struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		BlockedHere bool   `json:"blocked_here"`
	}
	list := func(persona string, user ...string) (int, []listed) {
		t.Helper()
		of := pat
		if len(user) > 0 {
			of = user[0]
		}
		code, body := do(t, f.srv, call{persona: persona, tenant: a}, http.MethodGet, "/api/admin/users/"+of+"/api-tokens", nil)
		var out []listed
		_ = json.Unmarshal(body, &out)
		return code, out
	}
	if code, got := list("ta-sub"); code != http.StatusOK || len(got) != 1 || got[0].ID != made.APIToken.ID || got[0].Name != "loader" || got[0].BlockedHere {
		t.Fatalf("the tenant admin's list: %d %+v", code, got)
	}
	if code, got := list("dev-sub"); code != http.StatusOK || len(got) != 1 {
		t.Fatalf("a developer's list of a business user's tokens: %d %+v", code, got)
	}
	if code, _ := list("dev-sub", ta); code != http.StatusForbidden {
		t.Fatalf("a developer's list of the tenant admin's tokens: %d, want 403", code)
	}
	if code, body := do(t, f.srv, call{persona: "dev-sub", tenant: a}, http.MethodDelete, "/api/admin/users/"+ta+"/api-tokens/"+made.APIToken.ID, nil); code != http.StatusForbidden {
		t.Fatalf("a developer's revoke on the tenant admin: %d %s, want 403", code, body)
	}
	if code, body := do(t, f.srv, call{persona: "ta-sub", tenant: a}, http.MethodDelete, "/api/admin/users/"+dev+"/api-tokens/"+made.APIToken.ID, nil); code != http.StatusNotFound {
		t.Fatalf("revoking Pat's token as another person's: %d %s, want 404", code, body)
	}
	if code, body := do(t, f.srv, call{persona: "ta-sub", tenant: a}, http.MethodDelete, "/api/admin/users/"+pat+"/api-tokens/"+made.APIToken.ID, nil); code != http.StatusOK {
		t.Fatalf("the tenant admin's revoke: %d %s", code, body)
	}

	if code, out := me(a); code != http.StatusUnauthorized {
		t.Fatalf("after: the token in the administrator's tenant: %d %v, want 401", code, out)
	}
	if code, out := me(b); code != http.StatusOK || out["customer_id"] != b {
		t.Fatalf("after: the token in the person's other tenant: %d %v, want served there", code, out)
	}
	if code, out := me(""); code != http.StatusOK || out["customer_id"] != b {
		t.Fatalf("after: the token naming no tenant: %d %v, want served in %s", code, out, b)
	}
	if code, got := list("ta-sub"); code != http.StatusOK || len(got) != 1 || !got[0].BlockedHere {
		t.Fatalf("the tenant admin's list after: %d %+v", code, got)
	}
	code, body = do(t, f.srv, call{persona: "pat-sub", tenant: a}, http.MethodGet, "/api/me/api-tokens", nil)
	var own []listed
	if code != http.StatusOK || json.Unmarshal(body, &own) != nil || len(own) != 1 {
		t.Fatalf("Pat's own list after: %d %s", code, body)
	}
	var revoked string
	if err := f.reader.db.QueryRow(ctxA, `SELECT metadata->>'scope' FROM audit.audit_event WHERE event_type = 'api_token.revoked' ORDER BY occurred_at DESC LIMIT 1`).Scan(&revoked); err != nil || revoked != "tenant" {
		t.Fatalf("audit of the revoke: %q, %v", revoked, err)
	}
}
