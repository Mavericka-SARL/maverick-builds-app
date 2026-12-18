package scim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	"github.com/mavericks-engine/mavericks/internal/tokenhash"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// SCIM tokens are stored under TOKEN_HASH_KEY as API tokens are: an old hash
// works while accepted and is renewed on use, one made under another key
// never does.
func TestSCIMTokensAreHashedUnderAKey(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	store := NewTokenStore(pool)
	key := strings.Repeat("k", tokenhash.MinKeyLength)
	t.Setenv(tokenhash.EnvVar, key)
	t.Setenv(tokenhash.LegacyEnvVar, "accept")
	plain := func(tok string) string { s := sha256.Sum256([]byte(tok)); return hex.EncodeToString(s[:]) }
	insert := func(hash func(string) string) (tok, id string) {
		t.Helper()
		tok, _, err := NewToken("0a1b2c3d-0000-4000-8000-000000000001")
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO identity.scim_token (name, token_hash, default_role)
			VALUES ('idp', $1, 'business_user') RETURNING id::text`, hash(tok)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return tok, id
	}
	storedHash := func(id string) (h string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT token_hash FROM identity.scim_token WHERE id = $1::uuid`, id).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	tok, id := insert(HashToken)
	if got, err := store.Verify(ctx, tok); err != nil || got.ID != id || !strings.HasPrefix(storedHash(id), tokenhash.Prefix) {
		t.Fatalf("a new token: %+v %v", got, err)
	}
	old, oldID := insert(plain)
	if _, err := store.Verify(ctx, old); err != nil || storedHash(oldID) != HashToken(old) {
		t.Fatalf("an old hash while accepted: %v, stored %q", err, storedHash(oldID))
	}
	unused, unusedID := insert(plain)
	t.Setenv(tokenhash.LegacyEnvVar, "refuse")
	if _, err := store.Verify(ctx, old); err != nil {
		t.Errorf("a renewed token with old hashes refused: %v", err)
	}
	if _, err := store.Verify(ctx, unused); !errors.Is(err, ErrBadToken) || storedHash(unusedID) != plain(unused) {
		t.Errorf("an old hash while refused: %v, want ErrBadToken and the row left alone", err)
	}
	t.Setenv(tokenhash.LegacyEnvVar, "accept")
	t.Setenv(tokenhash.EnvVar, strings.Repeat("o", tokenhash.MinKeyLength))
	forged, _ := insert(HashToken)
	t.Setenv(tokenhash.EnvVar, key)
	if _, err := store.Verify(ctx, forged); !errors.Is(err, ErrBadToken) {
		t.Errorf("a row hashed under another key: %v, want ErrBadToken", err)
	}
}
