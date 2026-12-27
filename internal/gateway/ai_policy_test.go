package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A tenant's administrators turn AI off, or allow chosen providers only, and
// the chat connector's hosts are held to it like the assistant.
func TestAIPolicySwitch(t *testing.T) {
	f := newDedicatedFixture(t, Deps{MCP: MCPConfig{Enabled: true, ResourceURL: "http://connector.test/mcp"}, License: enterpriseManager(t)})
	acme, ws, actx := f.tenant(t, "Acme")
	f.appIn(t, actx, ws, "Acme Sales")
	f.seed(t, actx, "tia", "ta@acme.test", "Tia", "tenant_admin", ws)
	f.seed(t, actx, "bo", "bo@acme.test", "Bo", "business_user", ws)
	f.seed(t, actx, "dee", "dee@acme.test", "Dee", "developer", ws)
	tia := call{persona: "tia", tenant: acme}
	put := func(c call, body any, want int) map[string]any {
		t.Helper()
		code, raw := do(t, f.srv, c, http.MethodPut, "/api/admin/ai-policy", body)
		if code != want {
			t.Fatalf("PUT %v as %s: %d %s, want %d", body, c.persona, code, raw, want)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	code, raw := do(t, f.srv, tia, http.MethodGet, "/api/admin/ai-policy", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"mode":"on"`) || !strings.Contains(string(raw), `"name":"DeepSeek"`) {
		t.Fatalf("a tenant that never chose: %d %s", code, raw)
	}
	put(call{persona: "bo", tenant: acme}, map[string]any{"mode": "off"}, http.StatusForbidden)
	put(tia, map[string]any{"mode": "only", "providers": []string{}}, http.StatusBadRequest)
	put(tia, map[string]any{"mode": "sometimes"}, http.StatusBadRequest)

	connector := connectMCP(t, f.srv.URL, "dev:bo")
	if _, errText := connector.call("list_models", nil); errText != "" {
		t.Fatalf("AI on: the connector reads: %s", errText)
	}
	if out := put(tia, map[string]any{"mode": "off"}, http.StatusOK); out["mode"] != "off" || out["updated_by"] == "" {
		t.Fatalf("off: %v", out)
	}
	if _, errText := connector.call("list_models", nil); !strings.Contains(errText, "AI is turned off for this workspace") {
		t.Errorf("AI off: the connector still reads (%q)", errText)
	}
	// Testing a key and listing a provider's models reach the provider too
	// (2026-12-27): the developer's and the administrator's alike.
	for _, c := range []struct {
		who  call
		path string
	}{{call{persona: "dee", tenant: acme}, "/api/ai/settings/test"}, {call{persona: "dee", tenant: acme}, "/api/ai/settings/models"}, {tia, "/api/admin/ai-settings/test"}} {
		code, raw := do(t, f.srv, c.who, http.MethodPost, c.path, map[string]any{"provider": "openai", "api_key": "sk-test"})
		if code != http.StatusForbidden || !strings.Contains(string(raw), "AI is turned off") {
			t.Errorf("AI off, %s: %d %s, want 403", c.path, code, raw)
		}
	}
	// The dev host is no known provider: "only" refuses it too.
	put(tia, map[string]any{"mode": "only", "providers": []string{"anthropic", "openai"}}, http.StatusOK)
	if _, errText := connector.call("list_models", nil); !strings.Contains(errText, "only through OpenAI and Anthropic") {
		t.Errorf("only: %q", errText)
	}
	put(tia, map[string]any{"mode": "on"}, http.StatusOK)
	if _, errText := connector.call("list_models", nil); errText != "" {
		t.Errorf("on again: %s", errText)
	}

	var n int
	if err := f.reader.db.QueryRow(actx, `SELECT count(*) FROM audit.audit_event WHERE event_type = 'tenant_ai_policy.updated'`).Scan(&n); err != nil || n != 3 {
		t.Errorf("audited changes: %d %v", n, err)
	}
}
