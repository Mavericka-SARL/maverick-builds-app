package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// Changing a key: with the old one as the previous key, the start-up pass
// seals every stored value again under the new one, once, after which the old
// key can go. The security check counts what still waits, and what no key
// opens.
func TestStoredSecretsMoveToANewKey(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	keyA, keyB := strings.Repeat("a", secretbox.MinKeyLength), strings.Repeat("b", secretbox.MinKeyLength)
	credX, credY := strings.Repeat("x", 32), strings.Repeat("y", 32)
	t.Setenv(secretbox.LegacyEnvVar, "")
	t.Setenv(secretbox.PreviousEnvVar, "")
	t.Setenv(integration.PreviousCredKeyEnvVar, "")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	seal := func(plain string) string {
		t.Helper()
		v, err := secretbox.Encrypt(plain)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Everything sealed under the old keys.
	t.Setenv(secretbox.EnvVar, keyA)
	t.Setenv("INTEGRATION_CRED_KEY", credX)
	var customer string
	if err := pool.QueryRow(ctx, `INSERT INTO core.customer (name) VALUES ('Northwind') RETURNING id::text`).Scan(&customer); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO identity."user" (keycloak_sub, email, display_name) VALUES ('rk-a', 'a@rk.test', 'A')`)
	exec(`INSERT INTO ai_assistant.llm_settings (user_id, api_key_enc) SELECT id, $1 FROM identity."user" WHERE keycloak_sub = 'rk-a'`, seal("sk-personal"))
	exec(`UPDATE ai_assistant.tenant_llm_settings SET api_key_enc = $1 WHERE customer_id IS NULL`, seal("sk-tenant"))
	exec(`INSERT INTO platform.license_key (token, license_id, edition, expires_at) VALUES ($1, 'lic-1', 'enterprise', now() + interval '1 year')`, seal("licence-token"))
	cred, err := integration.EncryptCredential([]byte(`{"password":"p"}`), customer, "sftp")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO core.tenant_credential (customer_id, kind, secret_enc) VALUES ($1::uuid, 'sftp', $2)`, customer, cred)
	readCred := func() (string, error) {
		var sealed string
		if err := pool.QueryRow(ctx, `SELECT secret_enc FROM core.tenant_credential WHERE customer_id = $1::uuid`, customer).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		b, err := integration.DecryptCredential(sealed, customer, "sftp")
		return string(b), err
	}
	stored := func() []string {
		t.Helper()
		var v [3]string
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT api_key_enc FROM ai_assistant.llm_settings WHERE api_key_enc IS NOT NULL),
			(SELECT api_key_enc FROM ai_assistant.tenant_llm_settings WHERE customer_id IS NULL),
			(SELECT token FROM platform.license_key)`).Scan(&v[0], &v[1], &v[2]); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, s := range v {
			plain, err := secretbox.Decrypt(s)
			if err != nil {
				plain = "unreadable: " + err.Error()
			}
			out = append(out, plain)
		}
		c, err := readCred()
		if err != nil {
			c = "unreadable: " + err.Error()
		}
		return append(out, c)
	}
	want := []string{"sk-personal", "sk-tenant", "licence-token", `{"password":"p"}`}
	same := func(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

	// New keys, the old ones as previous: everything opens, four wait.
	t.Setenv(secretbox.EnvVar, keyB)
	t.Setenv(secretbox.PreviousEnvVar, keyA)
	t.Setenv("INTEGRATION_CRED_KEY", credY)
	t.Setenv(integration.PreviousCredKeyEnvVar, credX)
	if got := stored(); !same(got, want) {
		t.Fatalf("under the previous keys: %v", got)
	}
	var keys securitycheck.Keys
	if err := countUnderKeys(ctx, pool, &keys); err != nil || keys.OnPrevious != 4 || keys.Unreadable != 0 {
		t.Fatalf("before the pass: %+v %v, want 4 waiting", keys, err)
	}

	if r, err := ResealStoredSecrets(ctx, pool, nil); err != nil || r.Moved != 4 || r.Unreadable != 0 {
		t.Fatalf("the pass: %+v %v, want 4 moved", r, err)
	}
	if r, err := ResealStoredSecrets(ctx, pool, nil); err != nil || r.Moved != 0 {
		t.Fatalf("a second pass: %+v %v, want none moved", r, err)
	}
	keys = securitycheck.Keys{}
	if err := countUnderKeys(ctx, pool, &keys); err != nil || keys.OnPrevious != 0 || keys.Unreadable != 0 {
		t.Fatalf("after the pass: %+v %v, want nothing waiting", keys, err)
	}

	// The old keys removed: everything opens under the new ones alone.
	t.Setenv(secretbox.PreviousEnvVar, "")
	t.Setenv(integration.PreviousCredKeyEnvVar, "")
	if got := stored(); !same(got, want) {
		t.Fatalf("under the new keys alone: %v", got)
	}
	if r, err := ResealStoredSecrets(ctx, pool, nil); err != nil || r != (Resealed{}) {
		t.Errorf("without a previous key the pass does nothing: %+v %v", r, err)
	}

	// A key changed without keeping the one before: counted, and left alone.
	t.Setenv(secretbox.EnvVar, strings.Repeat("c", secretbox.MinKeyLength))
	keys = securitycheck.Keys{}
	if err := countUnderKeys(ctx, pool, &keys); err != nil || keys.Unreadable != 3 {
		t.Errorf("after a change without the previous key: %+v %v, want 3 unreadable", keys, err)
	}
}
