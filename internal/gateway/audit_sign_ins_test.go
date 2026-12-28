package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// Sign-in records in the audit export (source=sign_ins), and a collector that
// pulls with a read-only API token (2026-12-27): a tenant's people's records
// only, page by page with a cursor; every account's for a platform
// administrator; the token reads, and changes nothing.
func TestAuditExportSignInsWithAReadOnlyToken(t *testing.T) {
	f := newDedicatedFixture(t, Deps{License: enterpriseManager(t)})
	acme, ws, actx := f.tenant(t, "Acme")
	_, ows, octx := f.tenant(t, "Other")
	f.seed(t, actx, "ann", "ann@acme.test", "Ann", "tenant_admin", ws)
	f.seed(t, actx, "bob", "bob@acme.test", "Bob", "business_user", ws)
	f.seed(t, octx, "olga", "olga@other.test", "Olga", "tenant_admin", ows)
	now := time.Now()
	ev := func(id string, ago time.Duration, typ, sub, user string) keycloak.Event {
		return keycloak.Event{ID: id, Time: now.Add(-ago).UnixMilli(), Type: typ, ClientID: "mavericks-web", UserID: sub, IPAddress: "203.0.113.7", Details: map[string]string{"username": user}}
	}
	if err := keepSignIns(f.ctx, f.control, []keycloak.Event{
		ev("00000000-0000-0000-0000-00000000000a", 3*time.Minute, "LOGIN", "ann", "ann"),
		ev("00000000-0000-0000-0000-00000000000b", 2*time.Minute, "LOGIN_ERROR", "bob", "bob"),
		ev("00000000-0000-0000-0000-00000000000c", 2*time.Minute, "LOGIN", "olga", "olga"),
		ev("00000000-0000-0000-0000-00000000000d", time.Minute, "LOGIN_ERROR", "", "admin"),
	}); err != nil {
		t.Fatal(err)
	}
	// Copied a minute ago: a collector's page reads rows the copy wrote at
	// least half a minute before.
	settle := func() {
		t.Helper()
		if _, err := f.control.Exec(f.ctx, `UPDATE platform.sign_in_event SET copied_at = now() - interval '1 minute'`); err != nil {
			t.Fatal(err)
		}
	}
	settle()

	raw, _ := json.Marshal(map[string]any{"name": "siem", "access": "read"})
	code, body := do(t, f.srv, call{persona: "ann", tenant: acme}, http.MethodPost, "/api/me/api-tokens", json.RawMessage(raw))
	var made struct {
		Token string `json:"token"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &made) != nil || made.Token == "" {
		t.Fatalf("token: %d %s", code, body)
	}
	pull := func(method, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(f.ctx, method, f.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+made.Token)
		req.Header.Set("X-Tenant-Id", acme)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// Page by page: Ann's and Bob's, nobody else's.
	var types, ids []string
	after, first := "", ""
	for range 4 {
		path := "/api/admin/audit/export?source=sign_ins&format=jsonl&limit=1"
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		code, out := pull(http.MethodGet, path)
		if code != http.StatusOK {
			t.Fatalf("pull: %d %s", code, out)
		}
		after = ""
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatalf("line %q: %v", line, err)
			}
			if c, ok := row["next_cursor"].(string); ok {
				after = c
				if first == "" {
					first = c
				}
				continue
			}
			types, ids = append(types, row["event_type"].(string)), append(ids, row["actor_name"].(string))
		}
		if after == "" {
			break
		}
	}
	if strings.Join(types, ",") != "sign_in.login,sign_in.login_error" || strings.Join(ids, ",") != "Ann Real,Bob Real" {
		t.Fatalf("Acme's pull: %v by %v, want Ann's sign-in and Bob's failure", types, ids)
	}

	// A record copied late, older than Ann's sign-in the cursor is past,
	// comes in the next pull all the same (2026-12-28): pages follow the
	// order of the copy. One copied this moment waits its half minute.
	if err := keepSignIns(f.ctx, f.control, []keycloak.Event{ev("00000000-0000-0000-0000-00000000000e", 20*time.Minute, "LOGIN_ERROR", "bob", "bob")}); err != nil {
		t.Fatal(err)
	}
	again := func() string {
		t.Helper()
		code, out := pull(http.MethodGet, "/api/admin/audit/export?source=sign_ins&format=jsonl&limit=10&after="+url.QueryEscape(first))
		if code != http.StatusOK {
			t.Fatalf("pull again: %d %s", code, out)
		}
		return out
	}
	if out := again(); strings.Contains(out, "00000000-0000-0000-0000-00000000000e") {
		t.Fatalf("a record copied this moment was served before it settled: %s", out)
	}
	settle()
	if out := again(); !strings.Contains(out, "00000000-0000-0000-0000-00000000000e") || !strings.Contains(out, "00000000-0000-0000-0000-00000000000b") {
		t.Fatalf("after the cursor past Ann's sign-in: %s, want Bob's failure and the late one", out)
	}
	// The audit events too, with the same token; and it changes nothing.
	if code, out := pull(http.MethodGet, "/api/admin/audit/export?format=jsonl&limit=10"); code != http.StatusOK {
		t.Fatalf("the audit events with a read-only token: %d %s", code, out)
	}
	if code, _ := pull(http.MethodPut, "/api/admin/audit/settings"); code != http.StatusForbidden {
		t.Fatalf("a read-only token changed the retention: %d, want 403", code)
	}

	// The platform administrator, no tenant named: every account's, the
	// unknown name and the late one too.
	code, body = do(t, f.srv, f.pa, http.MethodGet, "/api/admin/audit/export?source=sign_ins&format=csv", nil)
	if out := string(body); code != http.StatusOK || strings.Count(out, "sign_in.login") != 5 || !strings.Contains(out, "admin") {
		t.Fatalf("the installation's sign-ins: %d %s", code, out)
	}
	if code, _ := do(t, f.srv, call{persona: "ann", tenant: acme}, http.MethodGet, "/api/admin/audit/export?source=nothing", nil); code != http.StatusBadRequest {
		t.Fatalf("an unknown source: %d, want 400", code)
	}
}
