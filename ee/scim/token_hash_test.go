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

// SCIM tokens are stored under TOKEN_HASH_KEY as API tokens are: only a
// token stored under the key works. One stored the old way is refused with
// ErrOldToken, so that its holder learns why; one made under another key is
// unknown.
func TestSCIMTokensAreHashedUnderAKey(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	store := NewTokenStore(pool)
	key := strings.Repeat("k", tokenhash.MinKeyLength)
	t.Setenv(tokenhash.EnvVar, key)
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
	if _, err := store.Verify(ctx, old); !errors.Is(err, ErrOldToken) || !errors.Is(err, ErrBadToken) || storedHash(oldID) != plain(old) {
		t.Errorf("a token stored the old way: %v, want ErrOldToken and the row left alone", err)
	}
	t.Setenv(tokenhash.EnvVar, strings.Repeat("o", tokenhash.MinKeyLength))
	forged, _ := insert(HashToken)
	t.Setenv(tokenhash.EnvVar, key)
	if _, err := store.Verify(ctx, forged); !errors.Is(err, ErrBadToken) || errors.Is(err, ErrOldToken) {
		t.Errorf("a row hashed under another key: %v, want ErrBadToken", err)
	}
	if _, err := store.Verify(ctx, "scim_nonsense"); !errors.Is(err, ErrBadToken) || errors.Is(err, ErrOldToken) {
		t.Errorf("a token nobody made: %v, want ErrBadToken", err)
	}
}
