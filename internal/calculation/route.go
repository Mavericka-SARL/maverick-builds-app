package calculation

import (
	"context"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
)

// One gateway owns a revision's passes (stage 3 of the in-memory layer,
// 2026-12-16): its memory holds the revision as its own passes left it, so
// it reads nothing again before a pass, and the requests of every gateway
// merge into its one queue. A gateway receiving a write whose revision
// another owns sends the pass there (PassRouter) and waits for it, so the
// write's pending mark is lifted when the pass has landed, as before. Which
// gateway owns what is the router's business (internal/gateway); this
// package only asks it, and runs what it is sent.

// PassRequest is a pass's request as it travels between gateways.
type PassRequest struct {
	IDs            []string                                `json:"ids,omitempty"`
	Cells          []ChangedCell                           `json:"cells,omitempty"`
	Forced         map[string]bool                         `json:"forced,omitempty"`
	Members        map[string][]string                     `json:"members,omitempty"`
	Readers        []string                                `json:"readers,omitempty"`
	Removed        map[string][]string                     `json:"removed,omitempty"`
	RemovedReaders map[string][]string                     `json:"removed_readers,omitempty"`
	RemovedHeld    map[string]map[string]map[string]string `json:"removed_held,omitempty"`
	Requests       []int64                                 `json:"requests,omitempty"`
}

func (r passRequest) export() PassRequest {
	return PassRequest{IDs: r.ids, Cells: r.cells, Forced: r.forced, Members: r.members, Readers: r.readers,
		Removed: r.removed, RemovedReaders: r.removedReaders, RemovedHeld: r.removedHeld, Requests: r.requests}
}

func (r PassRequest) internal() passRequest {
	return passRequest{ids: r.IDs, cells: r.Cells, forced: r.Forced, members: r.Members, readers: r.Readers,
		removed: r.Removed, removedReaders: r.RemovedReaders, removedHeld: r.RemovedHeld, requests: r.Requests}
}

// PassRouter decides where a revision's pass runs.
type PassRouter interface {
	// Route runs req where revisionID's owner is and reports true, with the
	// pass's error; false: this gateway runs it.
	Route(ctx context.Context, pool PoolStore, modelID, revisionID string, req PassRequest) (bool, error)
}

// PoolStore is what a router reads ownership through: the store's pool.
type PoolStore interface {
	Pool() *pgxpool.Pool
}

var router atomic.Pointer[routerHolder]

type routerHolder struct{ r PassRouter }

// SetPassRouter makes r decide where passes run (nil: every pass runs
// where it was asked for).
func SetPassRouter(r PassRouter) {
	if r == nil {
		router.Store(nil)
		return
	}
	router.Store(&routerHolder{r})
}

type routedKey struct{}

// routed marks ctx as a pass another gateway sent here: it runs here.
func routed(ctx context.Context) bool {
	v, _ := ctx.Value(routedKey{}).(bool)
	return v
}

// route sends req to its revision's owner when another gateway is; true
// with the pass's error when it ran there.
func (s *Scheduler) route(ctx context.Context, modelID, revisionID string, req passRequest) (bool, error) {
	h := router.Load()
	if h == nil || s.store.pool == nil || routed(ctx) {
		return false, nil
	}
	return h.r.Route(ctx, s.store, modelID, revisionID, req.export())
}

// RunRouted runs a pass another gateway sent here (PassRouter), on store:
// it queues with this gateway's own passes over the revision and is never
// sent on.
func (s *Scheduler) RunRouted(ctx context.Context, modelID, revisionID string, req PassRequest) error {
	defs, err := s.store.LoadModelMetrics(ctx, modelID, revisionID)
	if err != nil {
		return err
	}
	return s.recalcRequest(context.WithValue(ctx, routedKey{}, true), modelID, revisionID, defs, req.internal())
}
