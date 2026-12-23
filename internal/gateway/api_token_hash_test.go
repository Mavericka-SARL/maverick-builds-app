package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/tokenhash"
)

// A token is stored under TOKEN_HASH_KEY, so a row written by someone without
// the key opens nothing. One stored before there was a key no longer works:
// its holder is told to make a new one, and the start-up pass revokes it.
func TestAPITokensAreHashedUnderAKey(t *testing.T) {
	f := setupDevAuthoringFixture(t)
	ctx := context.Background()
	key, otherKey := strings.Repeat("k", tokenhash.MinKeyLength), strings.Repeat("o", tokenhash.MinKeyLength)
	t.Setenv(tokenhash.EnvVar, key)

	call := func(raw string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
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
	row := func(id string) (hash string, revoked bool) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT token_hash, revoked_at IS NOT NULL FROM platform.api_token WHERE id = $1::uuid`, id).Scan(&hash, &revoked); err != nil {
			t.Fatal(err)
		}
		return hash, revoked
	}
	plain := func(raw string) string { s := sha256.Sum256([]byte(raw)); return hex.EncodeToString(s[:]) }

	raw, id := insert(tokenhash.Hash)
	if got, _ := call(raw); got != http.StatusOK {
		t.Fatalf("a new token: %d", got)
	}

	old, oldID := insert(plain)
	if got, body := call(old); got != http.StatusUnauthorized || !strings.Contains(body, "make a new one") {
		t.Errorf("a token stored the old way: %d %s, want 401 telling to make a new one", got, body)
	}
	if h, revoked := row(oldID); h != plain(old) || revoked {
		t.Errorf("refusing it changed its row: %q revoked=%v", h, revoked)
	}

	t.Setenv(tokenhash.EnvVar, otherKey)
	forged, _ := insert(tokenhash.Hash)
	t.Setenv(tokenhash.EnvVar, key)
	if got, body := call(forged); got != http.StatusUnauthorized || strings.Contains(body, "make a new one") {
		t.Errorf("a row hashed under another key: %d %s, want the plain 401", got, body)
	}

	// The start-up pass revokes what is stored the old way, once, and leaves
	// keyed rows alone; without a key (dev mode) it does nothing.
	t.Setenv(tokenhash.EnvVar, "")
	if n, err := RevokeOldTokens(ctx, f.pool, nil); n != 0 || err != nil {
		t.Fatalf("without a key: revoked %d, %v", n, err)
	}
	t.Setenv(tokenhash.EnvVar, key)
	if n, err := RevokeOldTokens(ctx, f.pool, nil); n < 1 || err != nil {
		t.Fatalf("revoked %d, %v; want the old row at least", n, err)
	}
	if _, revoked := row(oldID); !revoked {
		t.Error("the old row is not revoked")
	}
	if _, revoked := row(id); revoked {
		t.Error("a keyed row was revoked")
	}
	if n, err := RevokeOldTokens(ctx, f.pool, nil); n != 0 || err != nil {
		t.Errorf("a second run: revoked %d, %v; want none", n, err)
	}
	if got, body := call(old); got != http.StatusUnauthorized || !strings.Contains(body, "make a new one") {
		t.Errorf("the revoked old token: %d %s, want 401 telling to make a new one", got, body)
	}
	if got, _ := call(raw); got != http.StatusOK {
		t.Errorf("the new token after the pass: %d", got)
	}
}
