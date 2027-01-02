package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The AI Advisor asks the tenant's AI switch (docs/AI_KEYS.md) like every
// other AI path: off, its chat, "Suggest with AI" and a new key are refused
// with the switch's reason; through chosen providers only, a key for another
// provider is refused and one for an allowed provider is not.
// Requirements: SEC-03
func TestAdvisorObeysTheTenantAISwitch(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-switch-test-secret")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	d := setupServiceDemoWith(t, ServicesConfig{AdvisorToken: testAdvisorToken})
	ctx := context.Background()
	admin := "switch-tenant-admin"
	var adminID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ($1, 'sw@demo.co', 'Sam Switch', $2::uuid) RETURNING id::text`, admin, d.custID).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role) VALUES ($1::uuid, 'tenant_admin')`, adminID); err != nil {
		t.Fatal(err)
	}
	modelQ := "?model_id=" + d.modelID
	d.call("PUT", "/api/developer/advisor-settings"+modelQ, d.dev, map[string]any{"chat_enabled": true})
	d.call("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "model": "test-model", "api_key": "sk-test-advisor"})
	reason := func() string {
		st := d.call("GET", "/api/advisor"+modelQ, d.westRep, nil)
		if st["ready"] == true {
			return "ready"
		}
		return fmt.Sprint(st["reason"])
	}
	if r := reason(); strings.Contains(r, "administrators") {
		t.Fatalf("refused with the switch on: %s", r)
	}

	d.call("PUT", "/api/admin/ai-policy", admin, map[string]any{"mode": "off"})
	if r := reason(); !strings.Contains(r, "AI is turned off for this workspace") {
		t.Fatalf("chat with AI off: %s", r)
	}
	conv := d.call("POST", "/api/advisor/conversations", d.westRep, map[string]any{"model_id": d.modelID})
	if status, raw := d.req("POST", "/api/advisor/conversations/"+idOf(conv)+"/messages", d.westRep, map[string]any{"text": "hello"}); status < 400 || !strings.Contains(string(raw), "turned off") {
		t.Fatalf("a message with AI off: %d %s", status, raw)
	}
	if status, raw := d.req("POST", "/api/business-admin/models/"+d.modelID+"/description/suggest", d.dev, map[string]any{}); status != http.StatusForbidden || !strings.Contains(string(raw), "turned off") {
		t.Fatalf("Suggest with AI, AI off: %d %s", status, raw)
	}
	if status, raw := d.req("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"api_key": "sk-another"}); status != http.StatusForbidden || !strings.Contains(string(raw), "turned off") {
		t.Fatalf("a new key with AI off: %d %s", status, raw)
	}
	// The key page still opens, and says why.
	if view := d.call("GET", "/api/developer/advisor-key"+modelQ, d.dev, nil); !strings.Contains(fmt.Sprint(view["error"]), "turned off") {
		t.Fatalf("key page with AI off: %v", view)
	}

	d.call("PUT", "/api/admin/ai-policy", admin, map[string]any{"mode": "only", "providers": []string{"anthropic"}})
	if r := reason(); !strings.Contains(r, "only through Anthropic") {
		t.Fatalf("an OpenAI key with Anthropic only: %s", r)
	}
	if status, raw := d.req("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "openai", "api_key": "sk-another"}); status != http.StatusForbidden {
		t.Fatalf("an OpenAI key stored with Anthropic only: %d %s", status, raw)
	}
	if status, raw := d.req("PUT", "/api/developer/advisor-key"+modelQ, d.dev, map[string]any{"provider": "anthropic", "model": "test-model", "api_key": "sk-ant-test"}); status != http.StatusOK {
		t.Fatalf("an Anthropic key with Anthropic only: %d %s", status, raw)
	}
	if r := reason(); strings.Contains(r, "administrators") {
		t.Fatalf("refused with an allowed provider: %s", r)
	}
}
