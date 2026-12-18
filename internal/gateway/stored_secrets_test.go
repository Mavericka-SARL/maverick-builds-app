package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// Secrets saved before the deployment had a key are encrypted at the first
// start with one and left alone at the next; a person with no key of their
// own keeps none.
func TestStoredSecretsAreEncryptedAtStart(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	t.Setenv(secretbox.LegacyEnvVar, "")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO identity."user" (keycloak_sub, email, display_name) VALUES ('ss-a', 'a@ss.test', 'A'), ('ss-b', 'b@ss.test', 'B')`)
	exec(`INSERT INTO ai_assistant.llm_settings (user_id, api_key_enc) SELECT id, 'sk-personal' FROM identity."user" WHERE keycloak_sub = 'ss-a'`)
	exec(`INSERT INTO ai_assistant.llm_settings (user_id, api_key_enc) SELECT id, NULL FROM identity."user" WHERE keycloak_sub = 'ss-b'`)
	exec(`UPDATE ai_assistant.tenant_llm_settings SET api_key_enc = 'sk-tenant' WHERE customer_id IS NULL`)
	exec(`INSERT INTO platform.license_key (token, license_id, edition, expires_at) VALUES ('licence-token', 'lic-1', 'enterprise', now() + interval '1 year')`)

	// The three values, in storedSecrets' order.
	stored := func() [3]string {
		t.Helper()
		var v [3]string
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT api_key_enc FROM ai_assistant.llm_settings WHERE api_key_enc IS NOT NULL),
			(SELECT api_key_enc FROM ai_assistant.tenant_llm_settings WHERE customer_id IS NULL),
			(SELECT token FROM platform.license_key)`).Scan(&v[0], &v[1], &v[2]); err != nil {
			t.Fatal(err)
		}
		return v
	}
	plain := [3]string{"sk-personal", "sk-tenant", "licence-token"}

	t.Setenv(secretbox.EnvVar, "")
	if n, err := EncryptStoredSecrets(ctx, pool, nil); n != 0 || err != nil || stored() != plain {
		t.Fatalf("without a key: n=%d err=%v stored=%v", n, err, stored())
	}

	t.Setenv(secretbox.EnvVar, strings.Repeat("k", secretbox.MinKeyLength))
	if n, err := EncryptStoredSecrets(ctx, pool, nil); n != 3 || err != nil {
		t.Fatalf("first start: n=%d err=%v, want 3", n, err)
	}
	first := stored()
	for i, v := range first {
		if !strings.HasPrefix(v, secretbox.Prefix) || strings.Contains(v, plain[i]) {
			t.Errorf("%s.%s = %q, want it encrypted", storedSecrets[i].table, storedSecrets[i].column, v)
		}
		if back, err := secretbox.Decrypt(v); err != nil || back != plain[i] {
			t.Errorf("%s decrypts to %q (%v), want %q", storedSecrets[i].table, back, err, plain[i])
		}
	}
	if n, err := EncryptStoredSecrets(ctx, pool, nil); n != 0 || err != nil || stored() != first {
		t.Fatalf("second start: n=%d err=%v, want the values left alone", n, err)
	}
}

// With a database per tenant every one of them is covered, and one that fails
// is named without stopping the others.
func TestStoredSecretsAreEncryptedInEveryTenantDatabase(t *testing.T) {
	f := newDedicatedFixture(t, Deps{})
	broken, _, _ := f.tenant(t, "Broken Co")
	healthy, _, _ := f.tenant(t, "Healthy Co")
	t.Setenv(secretbox.LegacyEnvVar, "")
	t.Setenv(secretbox.EnvVar, strings.Repeat("k", secretbox.MinKeyLength))
	exec := func(tenant, sql string) {
		t.Helper()
		pool, err := f.router.Pool(f.ctx, tenant)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(f.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(broken, `ALTER TABLE ai_assistant.llm_settings RENAME TO llm_settings_away`)
	exec(healthy, `UPDATE ai_assistant.tenant_llm_settings SET api_key_enc = 'sk-healthy' WHERE customer_id IS NULL`)

	n, err := EncryptStoredSecrets(f.ctx, f.control, f.router)
	if err == nil || !strings.Contains(err.Error(), broken) || strings.Contains(err.Error(), healthy) {
		t.Fatalf("err = %v, want it to name %s only", err, broken)
	}
	if n != 1 {
		t.Fatalf("encrypted %d, want the healthy tenant's one", n)
	}
	pool, err := f.router.Pool(f.ctx, healthy)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := pool.QueryRow(f.ctx, `SELECT api_key_enc FROM ai_assistant.tenant_llm_settings WHERE customer_id IS NULL`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if back, err := secretbox.Decrypt(stored); !strings.HasPrefix(stored, secretbox.Prefix) || err != nil || back != "sk-healthy" {
		t.Fatalf("stored %q opens to %q (%v)", stored, back, err)
	}
}
