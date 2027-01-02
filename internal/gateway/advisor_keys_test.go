package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// The AI Advisor's key (D2), in the AI Developer's order: an enforced tenant
// key, the application's, an unenforced tenant key, the server's
// environment key; never answered; limits the lower of the application's
// and the tenant's, the server's ceiling on its own key; the developer sets
// the application's, the tenant admin the tenant's, nobody else either.
// Requirements: SEC-03
func TestAdvisorKeyOrder(t *testing.T) {
	t.Setenv("AI_KEY_ENCRYPTION_SECRET", "advisor-key-test-secret")
	t.Setenv("OPENAI_API_KEY", "sk-server")
	t.Setenv("ADVISOR_MAX_CALLS_PER_DAY", "40")
	d := setupSalesDemo(t)
	svc := NewServices(ServicesConfig{})
	d.srv = httptest.NewServer(NewHandlerWithDeps(logger.New("test"), d.pool, nil, Deps{Services: svc}))
	t.Cleanup(d.srv.Close)
	ctx := context.Background()
	h := svc.h
	admin := "advisor-tenant-admin"
	var adminID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ($1, 'ta@demo.co', 'Tess Admin', $2::uuid) RETURNING id::text`, admin, d.custID).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role) VALUES ($1::uuid, 'tenant_admin')`, adminID); err != nil {
		t.Fatal(err)
	}
	devPath := "/api/developer/advisor-key?model_id=" + d.modelID
	choose := func() advisorKeyChoice {
		t.Helper()
		c, err := h.chooseAdvisorKey(ctx, d.custID, d.appID)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Nothing stored: the server's key, at the server's limit.
	if c := choose(); c.Source != "server" || c.apiKey != "sk-server" || !c.ServerPays || c.Daily != 40 || c.DailyBy != "server" {
		t.Fatalf("no key stored: %+v", c)
	}
	// The developer's key for the application, with a daily limit above the server's.
	out := d.call("PUT", devPath, d.dev, map[string]any{"provider": "anthropic", "model": "claude-x", "api_key": "sk-app", "daily_limit": 100})
	if out["has_key"] != true || out["api_key"] != nil {
		t.Fatalf("the developer's key: %v", out)
	}
	if c := choose(); c.Source != "application" || c.Provider != "anthropic" || c.apiKey != "sk-app" || c.ServerPays || c.Daily != 100 || c.DailyBy != "application" {
		t.Fatalf("the application's key: %+v", c)
	}
	// An unenforced tenant key does not displace the application's; its lower limit counts.
	d.call("PUT", "/api/admin/advisor-key", admin, map[string]any{"provider": "openai", "api_key": "sk-tenant", "daily_limit": 60})
	if c := choose(); c.Source != "application" || c.Daily != 60 || c.DailyBy != "tenant" {
		t.Fatalf("an unenforced tenant key: %+v", c)
	}
	// Enforced: every application's Advisor uses the tenant's key.
	d.call("PUT", "/api/admin/advisor-key", admin, map[string]any{"enforced": true})
	if c := choose(); c.Source != "tenant_enforced" || c.apiKey != "sk-tenant" || c.Provider != "openai" {
		t.Fatalf("the enforced tenant key: %+v", c)
	}
	// The application's key removed, enforcement off: the tenant's key fills in.
	d.call("PUT", "/api/admin/advisor-key", admin, map[string]any{"enforced": false})
	d.call("DELETE", devPath, d.dev, nil)
	if c := choose(); c.Source != "tenant" || c.apiKey != "sk-tenant" {
		t.Fatalf("the unenforced tenant key alone: %+v", c)
	}
	// Refusals: enforcing with no key; an application enforcing; strangers.
	d.call("DELETE", "/api/admin/advisor-key", admin, nil)
	if status, _ := d.req("PUT", "/api/admin/advisor-key", admin, map[string]any{"enforced": true}); status != http.StatusBadRequest {
		t.Errorf("enforcing with no key: %d, want 400", status)
	}
	if status, _ := d.req("PUT", devPath, d.dev, map[string]any{"enforced": true}); status != http.StatusBadRequest {
		t.Errorf("an application enforcing: %d, want 400", status)
	}
	if status, _ := d.req("PUT", devPath, d.dev, map[string]any{"provider": "nobody"}); status != http.StatusBadRequest {
		t.Errorf("an unknown provider: %d, want 400", status)
	}
	for _, who := range []string{d.admin, d.westRep} {
		if status, _ := d.req("PUT", devPath, who, map[string]any{"api_key": "x"}); status != http.StatusForbidden {
			t.Errorf("%s sets the application's key: %d, want 403", who, status)
		}
		if status, _ := d.req("PUT", "/api/admin/advisor-key", who, map[string]any{"api_key": "x"}); status != http.StatusForbidden {
			t.Errorf("%s sets the tenant's key: %d, want 403", who, status)
		}
	}
	// The limits count: three calls against a limit of 3, the fourth refused, naming who set it.
	d.call("PUT", devPath, d.dev, map[string]any{"api_key": "sk-app", "daily_limit": 3})
	c := choose()
	for i := range 3 {
		if err := h.takeAdvisorCall(ctx, c, d.appID); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if err := h.takeAdvisorCall(ctx, c, d.appID); err == nil || !strings.Contains(err.Error(), "application's developer") {
		t.Errorf("the fourth call: %v", err)
	}
	if view := d.call("GET", devPath, d.dev, nil); view["in_use"].(map[string]any)["used_today"] != 3.0 {
		t.Errorf("calls used today: %v", view["in_use"])
	}
}

// The action policy (ACT-01, D25): the SOW's defaults, "configurable" off,
// the prohibited ones fixed; a developer sets a mode per model and role;
// a person in several roles gets the most cautious; every change logged.
// Requirements: ACT-01, ACT-02, ROL-02
func TestAdvisorActionPolicy(t *testing.T) {
	d := setupSalesDemo(t)
	svc := NewServices(ServicesConfig{})
	d.srv = httptest.NewServer(NewHandlerWithDeps(logger.New("test"), d.pool, nil, Deps{Services: svc}))
	t.Cleanup(d.srv.Close)
	ctx := context.Background()
	h := svc.h
	path := "/api/developer/action-policy?model_id=" + d.modelID
	mode := func(user, action string) string {
		t.Helper()
		m, _, err := h.advisorPolicyFor(ctx, user, d.modelID, action)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// Defaults.
	for action, want := range map[string]string{"read_analyse": "automatic", "save_proposed_values": "approval",
		"start_workflows": "off", "approve_workflow_steps": "off", "run_integrations": "approval"} {
		if got := mode(d.westRepID, action); got != want {
			t.Errorf("%s by default: %s, want %s", action, got, want)
		}
	}
	planners := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Planners"})["id"].(string)
	leads := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Leads"})["id"].(string)
	d.call("POST", "/api/business-admin/roles/"+planners+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	d.call("POST", "/api/business-admin/roles/"+leads+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	d.call("POST", "/api/business-admin/roles/"+leads+"/members", d.admin, map[string]any{"user_id": d.eastRepID})

	// Leads may start workflows automatically, planners with approval: West's
	// rep holds both and gets approval; East's rep, a lead only, automatic.
	d.call("PUT", path, d.dev, map[string]any{"role_id": leads, "action": "start_workflows", "mode": "automatic"})
	d.call("PUT", path, d.dev, map[string]any{"role_id": planners, "action": "start_workflows", "mode": "approval"})
	if got := mode(d.westRepID, "start_workflows"); got != "approval" {
		t.Errorf("two roles, the most cautious: %s, want approval", got)
	}
	if got := mode(d.eastRepID, "start_workflows"); got != "automatic" {
		t.Errorf("a lead: %s, want automatic", got)
	}
	// Every role of the model off for saving proposals; a role's own setting comes first.
	d.call("PUT", path, d.dev, map[string]any{"action": "save_proposed_values", "mode": "off"})
	d.call("PUT", path, d.dev, map[string]any{"role_id": leads, "action": "save_proposed_values", "mode": "limited", "limits": map[string]any{"max_values": 50}})
	if got := mode(d.eastRepID, "save_proposed_values"); got != "limited" {
		t.Errorf("a lead's own setting: %s, want limited", got)
	}
	if got := mode(d.westRepID, "save_proposed_values"); got != "off" {
		t.Errorf("a planner too (every role's off): %s, want off", got)
	}
	// Refusals: a prohibited action, limited without limits or where nothing is limited, an unknown mode, a stranger.
	for _, body := range []map[string]any{
		{"action": "change_model_structure", "mode": "approval"},
		{"action": "save_proposed_values", "mode": "limited"},
		{"action": "start_workflows", "mode": "limited", "limits": map[string]any{"max_values": 5}},
		{"action": "start_workflows", "mode": "sometimes"},
		{"role_id": "00000000-0000-0000-0000-000000000001", "action": "start_workflows", "mode": "off"},
	} {
		if status, _ := d.req("PUT", path, d.dev, body); status != http.StatusBadRequest {
			t.Errorf("%v: %d, want 400", body, status)
		}
	}
	for _, who := range []string{d.admin, d.westRep} {
		if status, _ := d.req("PUT", path, who, map[string]any{"action": "start_workflows", "mode": "automatic"}); status != http.StatusForbidden {
			t.Errorf("%s sets the policy: %d, want 403", who, status)
		}
	}
	// Removing a setting goes back to the default; every change is logged.
	view := d.call("PUT", path, d.dev, map[string]any{"role_id": leads, "action": "start_workflows", "mode": ""})
	if got := mode(d.eastRepID, "start_workflows"); got != "off" {
		t.Errorf("back to the default: %s, want off", got)
	}
	if n := len(asList(view["changes"])); n != 5 {
		t.Errorf("changes logged: %d, want 5", n)
	}

	// The policy stays out of a model export (D32): an imported model starts
	// with the policy's defaults, whatever the source allowed.
	ta := "policy-tenant-admin"
	var taID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ($1, 'pta@demo.co', 'Pat Admin', $2::uuid) RETURNING id::text`, ta, d.custID).Scan(&taID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role) VALUES ($1::uuid, 'tenant_admin')`, taID); err != nil {
		t.Fatal(err)
	}
	pkg := d.call("GET", "/api/admin/models/"+d.modelID+"/export?revision_id="+d.revID, ta, nil)
	if _, ok := pkg["advisor_policy"]; ok {
		t.Fatalf("the export carries the action policy: %v", pkg["advisor_policy"])
	}
	res := d.call("POST", "/api/admin/models/import", ta, map[string]any{"application_id": d.appID, "model_name": "Imported policy", "package": pkg})
	newModel, _ := res["model_id"].(string)
	if newModel == "" {
		t.Fatalf("the import: %v", res)
	}
	var imported int
	_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM service.action_policy WHERE model_id = $1::uuid`, newModel).Scan(&imported)
	if imported != 0 {
		t.Errorf("imported settings: %d, want none", imported)
	}
	if got, _, _ := h.advisorPolicyFor(ctx, d.eastRepID, newModel, "save_proposed_values"); got != policyApproval {
		t.Errorf("the imported model's setting: %s, want the default, approval", got)
	}
}
