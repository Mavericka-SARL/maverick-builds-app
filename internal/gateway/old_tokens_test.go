package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/ee/scim"
	"github.com/mavericks-engine/mavericks/internal/tokenhash"
)

// A SCIM token stored before tokens were hashed under a key is refused with
// words that tell the identity provider's administrator to make a new one.
func TestOldSCIMTokenIsToldToMakeANewOne(t *testing.T) {
	f := setupSsoFixture(t)
	ctx := context.Background()
	t.Setenv(tokenhash.EnvVar, strings.Repeat("k", tokenhash.MinKeyLength))
	tok, _, err := scim.NewToken(f.custID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(tok))
	if _, err := f.pool.Exec(ctx, `INSERT INTO identity.scim_token (name, token_hash, default_role) VALUES ('idp', $1, 'business_user')`,
		hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	code, body := f.do(t, f.srv, http.MethodGet, "/api/scim/v2/Users", nil, map[string]string{"Authorization": "Bearer " + tok, "X-Dev-User": ""})
	if code != http.StatusUnauthorized || !strings.Contains(string(body), "makes a new one") {
		t.Errorf("a SCIM token stored the old way: %d %s, want 401 telling to make a new one", code, body)
	}
}
