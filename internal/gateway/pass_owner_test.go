package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// TestPassesRunOnTheRevisionsOwner: a revision's passes run on the gateway
// owning it (pass_owner.go). Another gateway's pass is sent there over the
// internal listener; one calling with the wrong token runs its pass itself
// and leaves the revision with its owner; with the owner gone the revision
// is taken over and the pass runs where it was asked for; a gateway shutting
// down gives its revisions up.
func TestPassesRunOnTheRevisionsOwner(t *testing.T) {
	pool := testdb.New(t, migrationfs.FS, ".")
	ctx := context.Background()
	log := logger.New("pass-owners-test")
	const modelID = "00000000-0000-0000-0000-0000000000a1"
	const revisionID = "00000000-0000-0000-0001-0000000000a1"
	token := InternalToken("", "the secret every gateway holds")
	if token == "" || token == InternalToken("", "another secret") || InternalToken("explicit", "x") != "explicit" {
		t.Fatal("the internal token is not derived from the shared secret, or not overridden")
	}
	store := calculation.NewStore(pool)
	owner := func() string {
		t.Helper()
		var g string
		_ = pool.QueryRow(ctx, `SELECT gateway FROM runtime.revision_owner WHERE revision_id = $1::uuid`, revisionID).Scan(&g)
		return g
	}

	var ran atomic.Int32
	var b *PassOwners
	bsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran.Add(1)
		b.InternalHandler().ServeHTTP(w, r)
	}))
	b = NewPassOwners("gateway-b", strings.TrimPrefix(bsrv.URL, "http://"), token, pool, nil, log)
	a := NewPassOwners("gateway-a", "127.0.0.1:1", token, pool, nil, log)

	// B's first pass claims the revision, and runs on B.
	if sent, err := b.Route(ctx, store, modelID, revisionID, calculation.PassRequest{}); sent || err != nil {
		t.Fatalf("the owner's own pass was sent elsewhere (sent %v, %v)", sent, err)
	}
	if g := owner(); g != "gateway-b" {
		t.Fatalf("owner %q, want gateway-b", g)
	}
	// A's pass is sent to B and runs there.
	if sent, err := a.Route(ctx, store, modelID, revisionID, calculation.PassRequest{}); !sent || err != nil {
		t.Fatalf("a pass on another gateway was not sent to the owner (sent %v, %v)", sent, err)
	}
	if ran.Load() != 1 {
		t.Fatalf("the owner ran %d passes sent to it, want 1", ran.Load())
	}
	// A gateway with the wrong token runs its pass itself; B keeps the revision.
	wrong := NewPassOwners("gateway-c", "127.0.0.1:2", "not the token", pool, nil, log)
	if sent, _ := wrong.Route(ctx, store, modelID, revisionID, calculation.PassRequest{}); sent {
		t.Fatal("the owner ran a pass whose token it refused")
	}
	if g := owner(); g != "gateway-b" {
		t.Fatalf("a refused token took the revision over: owner %q", g)
	}
	// B gone: A takes the revision over and runs the pass itself.
	bsrv.Close()
	if sent, _ := a.Route(ctx, store, modelID, revisionID, calculation.PassRequest{}); sent {
		t.Fatal("a pass was reported run by an owner that is gone")
	}
	if g := owner(); g != "gateway-a" {
		t.Fatalf("owner %q after the owner went, want gateway-a", g)
	}
	// A shutting down gives the revision up.
	a.Release(ctx)
	if g := owner(); g != "" {
		t.Fatalf("owner %q after the release, want none", g)
	}
}
