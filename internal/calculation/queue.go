package calculation

import (
	"slices"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// passQueue folds the recalculations asked of one revision while a pass
// runs into the next pass, instead of running one pass per request. Every
// write that moves a calculated value asks for a pass (a cell, an import, a
// member), and each pass recalculates everything those inputs reach: forty
// uploads of 200 rows each queued forty passes, and the grid's calculated
// values settled almost three minutes after the last upload had answered,
// although every pass but the last recalculated values the next one would
// replace. A pass that starts after a request was made sees that request's
// writes, so one pass serves every request that arrived before it began.
//
// A request returns once a pass that began after it has finished — the same
// promise a pass of its own gave — so a caller that waits for its
// recalculation still sees it done.
type passQueue struct {
	mu             sync.Mutex
	cond           *sync.Cond
	running        bool
	pending        map[string]bool                         // metric ids the next pass calculates
	forced         map[string]bool                         // of those, the ones a request asked for without cells
	cells          []ChangedCell                           // the cells the next pass's requests wrote
	members        map[string][]string                     // the members whose properties they changed (dimension ID → codes)
	readers        []string                                // the metrics reading those members' properties
	removed        map[string][]string                     // the members deleted (dimension ID → codes)
	removedReaders map[string][]string                     // the readers of each removed dimension
	removedHeld    map[string]map[string]map[string]string // what the removed members held
	requests       []int64                                 // the pending recalculations the next pass answers for
	next           uint64                                  // the pass that takes pending when it starts
	done           uint64                                  // the last pass finished
	failed         map[uint64]error
}

type passQueueKey struct {
	pool                *pgxpool.Pool
	modelID, revisionID string
}

var passQueues sync.Map // passQueueKey → *passQueue

// queueFor is the pass queue of a revision on pool: requests share passes
// only on the same database, never with a store bound to a transaction
// (the AI Developer's dry run), whose writes are rolled back.
func queueFor(pool *pgxpool.Pool, modelID, revisionID string) *passQueue {
	key := passQueueKey{pool: pool, modelID: modelID, revisionID: revisionID}
	if q, ok := passQueues.Load(key); ok {
		return q.(*passQueue)
	}
	q := &passQueue{pending: map[string]bool{}, forced: map[string]bool{}, next: 1, failed: map[uint64]error{}}
	q.cond = sync.NewCond(&q.mu)
	v, _ := passQueues.LoadOrStore(key, q)
	return v.(*passQueue)
}

// run has metricIDs calculated by a pass that starts after this call: the
// caller runs it when no pass is running, and otherwise waits for the next
// pass, which one of the waiting callers runs with every metric asked for
// meanwhile. It returns the error of the pass that calculated metricIDs.
func (q *passQueue) run(metricIDs []string, pass func(metricIDs []string) error) error {
	return q.runRequest(passRequest{ids: metricIDs}, func(r passRequest) error { return pass(r.ids) })
}

// runRequest is run for a request that may name the cells it wrote: the
// pass gets every request's metrics and cells, and the metrics some
// request asked for without cells as forced.
func (q *passQueue) runRequest(req passRequest, pass func(passRequest) error) error {
	q.mu.Lock()
	for _, id := range req.ids {
		q.pending[id] = true
		if !req.followed() {
			q.forced[id] = true
		}
	}
	q.cells = append(q.cells, req.cells...)
	for dim, codes := range req.members {
		if q.members == nil {
			q.members = map[string][]string{}
		}
		q.members[dim] = append(q.members[dim], codes...)
	}
	for dim, codes := range req.removed {
		if q.removed == nil {
			q.removed = map[string][]string{}
		}
		q.removed[dim] = append(q.removed[dim], codes...)
	}
	for dim, byCode := range req.removedHeld {
		if q.removedHeld == nil {
			q.removedHeld = map[string]map[string]map[string]string{}
		}
		if q.removedHeld[dim] == nil {
			q.removedHeld[dim] = map[string]map[string]string{}
		}
		for code, props := range byCode {
			q.removedHeld[dim][code] = props
		}
	}
	for dim, ids := range req.removedReaders {
		if q.removedReaders == nil {
			q.removedReaders = map[string][]string{}
		}
		q.removedReaders[dim] = append(q.removedReaders[dim], ids...)
	}
	q.readers = append(q.readers, req.readers...)
	q.requests = append(q.requests, req.requests...)
	mine := q.next
	for q.done < mine {
		if q.running {
			q.cond.Wait()
			continue
		}
		q.running = true
		ids := make([]string, 0, len(q.pending))
		for id := range q.pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		merged := passRequest{ids: ids, cells: q.cells, forced: q.forced, members: q.members, readers: q.readers, removed: q.removed,
			removedReaders: q.removedReaders, removedHeld: q.removedHeld, requests: q.requests}
		q.pending, q.forced, q.cells, q.members, q.readers, q.removed, q.removedReaders, q.removedHeld = map[string]bool{}, map[string]bool{}, nil, nil, nil, nil, nil, nil
		q.requests = nil
		gen := q.next
		q.next++
		q.mu.Unlock()
		q.runPass(gen, merged, pass)
		q.mu.Lock()
	}
	err := q.failed[mine]
	q.mu.Unlock()
	return err
}

// runPass runs one pass and records it finished, even when it panics, so
// the revision's queue never waits on a pass that is gone.
func (q *passQueue) runPass(gen uint64, req passRequest, pass func(passRequest) error) {
	var err error
	defer func() {
		q.mu.Lock()
		if err != nil {
			q.failed[gen] = err
		}
		// Keep the errors a waiter may still read; older ones go.
		for g := range q.failed {
			if g+64 < gen {
				delete(q.failed, g)
			}
		}
		q.done, q.running = gen, false
		q.cond.Broadcast()
		q.mu.Unlock()
	}()
	err = pass(req)
}
