package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// A person sees the chat hosts they connected and ends one from the console
// (O043): Keycloak's consent for the host's client goes, with its offline
// tokens, and the end is audited. Only the connector clients are listed; a
// host never connected cannot be ended; the console's own client is not a
// connection.
func TestPersonSeesAndEndsTheirChatConnections(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	t.Setenv("DEV_MODE", "true")
	var user string
	if err := pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name) VALUES ('conn-sub', 'cat@conn.test', 'Cat') RETURNING id::text`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role) VALUES ($1::uuid, 'developer')`, user); err != nil {
		t.Fatal(err)
	}
	broker := newFakeBroker(t)
	broker.users["conn-sub"] = &fakeKCUser{Email: "cat@conn.test", First: "Cat", Last: "Real", Enabled: true}
	broker.consents["conn-sub"] = []map[string]any{
		{"clientId": "claude-connector", "grantedClientScopes": []string{"models:read", "grids:write"},
			"createdDate": 1765000000000, "lastUpdatedDate": 1765100000000,
			"additionalGrants": []map[string]string{{"client": "claude-connector", "key": "Offline Token"}}},
		{"clientId": "mavericks-web", "grantedClientScopes": []string{"openid"}, "createdDate": 1765000000000},
	}
	srv := httptest.NewServer(NewHandlerWithDeps(logger.New("test"), pool, nil, Deps{Keycloak: broker.client(), MCP: MCPConfig{Enabled: true}}))
	t.Cleanup(srv.Close)
	send := func(method, path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, nil)
		req.Header.Set("X-Dev-User", "conn-sub")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	type listed struct {
		Available   bool `json:"available"`
		Connections []struct {
			ClientID string `json:"client_id"`
			Host     string `json:"host"`
			Writes   bool   `json:"writes"`
			KeptOpen bool   `json:"kept_open"`
		} `json:"connections"`
	}
	code, body := send(http.MethodGet, "/api/me/connections")
	var got listed
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || !got.Available || len(got.Connections) != 1 {
		t.Fatalf("list: %d %s", code, body)
	}
	if c := got.Connections[0]; c.ClientID != "claude-connector" || c.Host != "Claude" || !c.Writes || !c.KeptOpen {
		t.Fatalf("the connection: %+v", c)
	}
	for _, client := range []string{"chatgpt-connector", "mavericks-web"} {
		if code, body := send(http.MethodDelete, "/api/me/connections/"+client); code != http.StatusNotFound {
			t.Fatalf("ending %s: %d %s, want 404", client, code, body)
		}
	}
	if code, body := send(http.MethodDelete, "/api/me/connections/claude-connector"); code != http.StatusOK {
		t.Fatalf("end: %d %s", code, body)
	}
	broker.mu.Lock()
	left := len(broker.consents["conn-sub"])
	broker.mu.Unlock()
	if left != 1 {
		t.Fatalf("consents left at the identity provider: %d, want the console's own", left)
	}
	code, body = send(http.MethodGet, "/api/me/connections")
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Connections) != 0 {
		t.Fatalf("list after: %d %s", code, body)
	}
	var host string
	if err := pool.QueryRow(ctx, `SELECT metadata->>'host' FROM audit.audit_event WHERE event_type = 'connector.disconnected'`).Scan(&host); err != nil || host != "Claude" {
		t.Fatalf("audit: %q, %v", host, err)
	}
}
