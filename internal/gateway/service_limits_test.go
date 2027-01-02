package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/services"
)

// A tenant admin sets their tenant's own limits on open forecasting jobs
// (owner, 2026-12-23): one person's and the tenant's, the tenant's at most
// the installation's, one person's at most the tenant's; the jobs of another
// tenant in the same database do not count; the change is audited; nobody
// but an administrator reaches the setting.
// Requirements: OPS-01
func TestServiceJobLimits(t *testing.T) {
	d := setupServiceDemoWith(t, ServicesConfig{MaxOpenPerTenant: 8})
	ctx := context.Background()
	admin := "limits-tenant-admin"
	var adminID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ($1, 'ta@demo.co', 'Tess Admin', $2::uuid) RETURNING id::text`, admin, d.custID).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role) VALUES ($1::uuid, 'tenant_admin')`, adminID); err != nil {
		t.Fatal(err)
	}
	forecasting := func(out map[string]any) map[string]any {
		for _, s := range out["services"].([]any) {
			if m := s.(map[string]any); m["service"] == "forecasting" {
				return m
			}
		}
		t.Fatalf("no forecasting in %v", out)
		return nil
	}

	out := d.call("GET", "/api/admin/service-limits", admin, nil)
	fc := forecasting(out)
	inst := out["installation"].(map[string]any)
	if inst["max_open_per_user"] != 5.0 || inst["max_open_per_tenant"] != 8.0 || fc["installed"] != true ||
		fc["max_open_per_user"] != 5.0 || fc["max_open_per_tenant"] != 8.0 || fc["own"].(map[string]any)["max_open_per_user"] != nil {
		t.Fatalf("the installation's limits: %v", out)
	}
	for _, body := range []map[string]any{
		{"service": "forecasting", "max_open_per_tenant": 9},                            // above the installation's
		{"service": "forecasting", "max_open_per_user": 3, "max_open_per_tenant": 2},    // one person above the tenant
		{"service": "forecasting", "max_open_per_user": 0},                              // none at all
		{"service": "weather", "max_open_per_user": 1},                                  // no such service
		{"service": "forecasting", "max_open_per_user": 1, "max_open_per_workspace": 2}, // a misspelt field
	} {
		if status, raw := d.req("PUT", "/api/admin/service-limits", admin, body); status != http.StatusBadRequest {
			t.Errorf("PUT %v: %d %s, want 400", body, status, raw)
		}
	}
	for _, who := range []string{d.dev, d.westRep} {
		if status, _ := d.req("GET", "/api/admin/service-limits", who, nil); status != http.StatusForbidden {
			t.Errorf("GET as %s: %d, want 403", who, status)
		}
		if status, _ := d.req("PUT", "/api/admin/service-limits", who, map[string]any{"service": "forecasting", "max_open_per_user": 50}); status != http.StatusForbidden {
			t.Errorf("PUT as %s: %d, want 403", who, status)
		}
	}

	// One open job per person: Dana's second is refused.
	fc = forecasting(d.call("PUT", "/api/admin/service-limits", admin, map[string]any{"service": "forecasting", "max_open_per_user": 1}))
	if fc["max_open_per_user"] != 1.0 || fc["max_open_per_tenant"] != 8.0 {
		t.Fatalf("after the change: %v", fc)
	}
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "fc-1", "version": "test", "wait_seconds": 0}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	body := func(h int) map[string]any { return d.forecastBody(d.unitsForecast(map[string]any{"horizon": h})) }
	if status, out := d.startForecast(d.dev, "one", body(1)); status != http.StatusCreated {
		t.Fatalf("the first job: %d %v", status, out)
	}
	if status, out := d.startForecast(d.dev, "two", body(2)); status != http.StatusTooManyRequests {
		t.Fatalf("a second open job for one person: %d %v, want 429", status, out)
	}
	var after string
	if err := d.pool.QueryRow(ctx, `SELECT metadata->>'per_user_after' FROM audit.audit_event WHERE event_type = 'service_job_limits.changed'
		ORDER BY occurred_at DESC LIMIT 1`).Scan(&after); err != nil || after != "1" {
		t.Errorf("the change's audit event: %q (%v)", after, err)
	}

	// The tenant's limit at 2, one person's back to the installation's (so 2):
	// another tenant's open jobs in the same database do not count.
	d.call("PUT", "/api/admin/service-limits", admin, map[string]any{"service": "forecasting", "max_open_per_tenant": 2})
	var other string
	if err := d.pool.QueryRow(ctx, `
		WITH c AS (INSERT INTO core.customer (name, plan) VALUES ('Other Co', 'enterprise') RETURNING id),
		     a AS (INSERT INTO core.application (customer_id, name, mode) SELECT id, 'Other app', 'planning' FROM c RETURNING id),
		     m AS (INSERT INTO core.model (application_id, name) SELECT id, 'Other model' FROM a RETURNING id, application_id)
		SELECT m.id::text FROM m`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := d.pool.Exec(ctx, `INSERT INTO service.job (service, kind, application_id, model_id, requested_by, subject, actions, trigger_type, input)
			SELECT 'forecasting', 'forecast', application_id, id, $2::uuid, 'other', '{}', 'api', '{}' FROM core.model WHERE id = $1::uuid`, other, adminID); err != nil {
			t.Fatal(err)
		}
	}
	if status, out := d.startForecast(d.dev, "three", body(3)); status != http.StatusCreated {
		t.Fatalf("the tenant's second job beside another tenant's three: %d %v", status, out)
	}
	// A second developer's first job is the tenant's third.
	dev2 := "limits-dev-2"
	if _, err := d.pool.Exec(ctx, `WITH u AS (INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ($1, 'dev2@demo.co', 'Dev Two', $2::uuid) RETURNING id)
		INSERT INTO identity.role_assignment (user_id, role, workspace_id) SELECT id, 'developer', $3::uuid FROM u`, dev2, d.custID, d.wsID); err != nil {
		t.Fatal(err)
	}
	status, refused := d.startForecast(dev2, "four", body(4))
	if msg, _ := refused["error"].(string); status != http.StatusTooManyRequests || !strings.Contains(msg, "this workspace has 2 forecasts and optimisations") {
		t.Fatalf("the tenant's third open job: %d %v, want 429 for the tenant", status, refused)
	}

	// Both back to the installation's.
	fc = forecasting(d.call("PUT", "/api/admin/service-limits", admin, map[string]any{"service": "forecasting"}))
	if fc["max_open_per_user"] != 5.0 || fc["max_open_per_tenant"] != 8.0 || fc["open_now"] != 2.0 {
		t.Errorf("back to the installation's: %v", fc)
	}
}

// TestOpenJobsWording: the limit's message counts one open job in the
// singular (the UAT of 2026-12-31 read "you have 1 forecasts and
// optimisations … when one of them ends").
func TestOpenJobsWording(t *testing.T) {
	for _, c := range []struct {
		service     string
		n           int
		count, when string
	}{
		{services.Forecasting, 1, "1 forecast or optimisation", "when it ends"},
		{services.Forecasting, 3, "3 forecasts and optimisations", "when one of them ends"},
		{services.Advisor, 1, "1 AI Advisor job", "when it ends"},
		{services.Advisor, 50, "50 AI Advisor jobs", "when one of them ends"},
	} {
		count, when := openJobs(c.service, c.n)
		if count != c.count || when != c.when {
			t.Errorf("openJobs(%s, %d) = %q, %q; want %q, %q", c.service, c.n, count, when, c.count, c.when)
		}
	}
}
