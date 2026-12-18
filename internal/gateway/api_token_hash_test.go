package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/tokenhash"
)

// A token is stored under TOKEN_HASH_KEY, so a row written by someone without
// the key opens nothing. One stored before there was a key works until old
// hashes are refused, and is renewed the first time it is used.
func TestAPITokensAreHashedUnderAKey(t *testing.T) {
	f := setupDevAuthoringFixture(t)
	ctx := context.Background()
	key, otherKey := strings.Repeat("k", tokenhash.MinKeyLength), strings.Repeat("o", tokenhash.MinKeyLength)
	t.Setenv(tokenhash.EnvVar, key)
	t.Setenv(tokenhash.LegacyEnvVar, "accept")

	status := func(raw string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		return resp.StatusCode
	}
	// insert writes a token's row as hash makes it and returns the token.
	insert := func(hash func(string) string) (raw, id string) {
		t.Helper()
		raw, hint, err := newAPIToken()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.pool.QueryRow(ctx, `INSERT INTO platform.api_token (keycloak_sub, name, token_hash, hint, access, expires_at)
			VALUES ('dev-audit-pa', 'hash test', $1, $2, 'read', now() + interval '1 day') RETURNING id::text`, hash(raw), hint).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return raw, id
	}
	storedHash := func(id string) (h string) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT token_hash FROM platform.api_token WHERE id = $1::uuid`, id).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	plain := func(raw string) string { s := sha256.Sum256([]byte(raw)); return hex.EncodeToString(s[:]) }

	raw, id := insert(tokenhash.Hash)
	if got := status(raw); got != http.StatusOK || !strings.HasPrefix(storedHash(id), tokenhash.Prefix) {
		t.Fatalf("a new token: %d, stored %q", got, storedHash(id))
	}

	old, oldID := insert(plain)
	if got := status(old); got != http.StatusOK {
		t.Fatalf("an old hash while accepted: %d", got)
	}
	if got := storedHash(oldID); got != tokenhash.Hash(old) {
		t.Fatalf("after use the old hash is %q, want it renewed", got)
	}

	unused, unusedID := insert(plain)
	t.Setenv(tokenhash.LegacyEnvVar, "refuse")
	if got := status(old); got != http.StatusOK {
		t.Errorf("a renewed token with old hashes refused: %d", got)
	}
	if got := status(unused); got != http.StatusUnauthorized || storedHash(unusedID) != plain(unused) {
		t.Errorf("an old hash while refused: %d, want 401 and the row left alone", got)
	}

	t.Setenv(tokenhash.LegacyEnvVar, "accept")
	t.Setenv(tokenhash.EnvVar, otherKey)
	forged, _ := insert(tokenhash.Hash)
	t.Setenv(tokenhash.EnvVar, key)
	if got := status(forged); got != http.StatusUnauthorized {
		t.Errorf("a row hashed under another key: %d, want 401", got)
	}
}
