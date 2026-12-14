package gateway

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A tenant made without the Getting started application gets it later from
// its administrator (O141): a platform administrator for any tenant, a
// tenant administrator for their own; once, since a second add is refused;
// the tenant list says which tenants hold it.
func TestAdministratorAddsGettingStartedLater(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	a, wsA, ctxA := f.tenant(t, "Later A")
	b, _, _ := f.tenant(t, "Later B")
	f.seed(t, ctxA, "later-ta", "ta@later.test", "Tia", "tenant_admin", wsA)
	ta := call{persona: "later-ta", tenant: a}
	held := func() map[string]bool {
		t.Helper()
		code, body := do(t, f.srv, f.pa, http.MethodGet, "/api/admin/tenants", nil)
		var list []struct {
			ID             string `json:"id"`
			GettingStarted bool   `json:"getting_started"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			t.Fatalf("tenants: %d %s", code, body)
		}
		out := map[string]bool{}
		for _, tn := range list {
			out[tn.ID] = tn.GettingStarted
		}
		return out
	}
	if h := held(); h[a] || h[b] {
		t.Fatalf("made without it, a tenant holds it: %v", h)
	}
	if code, body := do(t, f.srv, ta, http.MethodPost, "/api/admin/tenants/"+b+"/getting-started", nil); code != http.StatusForbidden {
		t.Fatalf("a tenant admin adding it to another tenant: %d %s, want 403", code, body)
	}
	code, body := do(t, f.srv, ta, http.MethodPost, "/api/admin/tenants/"+a+"/getting-started", nil)
	var made struct {
		ApplicationID string `json:"application_id"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &made) != nil || made.ApplicationID == "" {
		t.Fatalf("the tenant admin's add: %d %s", code, body)
	}
	var models int
	if err := f.reader.db.QueryRow(ctxA, `SELECT count(*) FROM core.model WHERE application_id = $1::uuid`, made.ApplicationID).Scan(&models); err != nil || models < 2 {
		t.Fatalf("the application holds %d model(s) (%v), want the tour and the guides", models, err)
	}
	if code, body := do(t, f.srv, ta, http.MethodPost, "/api/admin/tenants/"+a+"/getting-started", nil); code != http.StatusConflict {
		t.Fatalf("adding it twice: %d %s, want 409", code, body)
	}
	if code, body := do(t, f.srv, f.pa, http.MethodPost, "/api/admin/tenants/"+b+"/getting-started", nil); code != http.StatusOK {
		t.Fatalf("the platform admin's add: %d %s", code, body)
	}
	if h := held(); !h[a] || !h[b] {
		t.Fatalf("after: %v", h)
	}
}
