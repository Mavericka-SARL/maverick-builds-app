package calculation

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"
)

// Every pass read the values it needs from the database afresh: clf's
// 95,000 stored results took 220-280 ms of a driver change's one-second
// pass, read again on every change though only its last pass wrote them
// (development-programme copy, 2026-12-15). A metric's values read or written
// by a pass are kept here for the next ones, with the database's snapshot
// they were read at (or taken right after the pass's own write committed,
// under its revision lock), and served again only while nothing changed them
// since: no runtime.value_change row of the metric that snapshot does not see
// (migrations 211, 212) and the same other generation (definitions, a
// truncate). A kept copy older than heldMaxAge is read again (value changes
// are kept 30 minutes). A pass in a transaction of its own (the AI's plan
// check, rolled back) neither keeps nor reads them.

// heldMinCells: smaller metrics are read again (their read is cheap).
const heldMinCells = 5000

// heldMaxAge bounds how long a kept copy is served.
const heldMaxAge = 20 * time.Minute

// heldDefaultCells bounds the cells kept, all metrics together;
// CALC_HELD_CACHE_CELLS sets it (0: nothing is kept).
const heldDefaultCells = 2_000_000

type heldEntry struct {
	values map[string]float64
	snap   string
	gen    int64
	at     time.Time
}

type heldCache struct {
	mu    sync.Mutex
	byKey map[string]*heldEntry
	order []string
	cells int64
	limit int64
}

var acrossPasses = &heldCache{byKey: map[string]*heldEntry{}, limit: heldLimit()}

func heldLimit() int64 {
	if v := os.Getenv("CALC_HELD_CACHE_CELLS"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return heldDefaultCells
}

func (c *heldCache) get(key string) *heldEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byKey[key]
}

func (c *heldCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.byKey[key]; e != nil {
		c.cells -= int64(len(e.values))
		delete(c.byKey, key)
	}
}

func (c *heldCache) put(key string, e *heldEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.byKey[key]; old != nil {
		c.cells -= int64(len(old.values))
	} else {
		c.order = append(c.order, key)
	}
	c.byKey[key] = e
	c.cells += int64(len(e.values))
	for c.cells > c.limit && len(c.order) > 0 {
		k := c.order[0]
		c.order = c.order[1:]
		if old := c.byKey[k]; old != nil {
			c.cells -= int64(len(old.values))
			delete(c.byKey, k)
		}
	}
}

// keepsAcrossPasses reports whether s keeps values across passes: on a pool
// (not a transaction of its own), with room for some.
func (s *Scheduler) keepsAcrossPasses() bool {
	return s.store != nil && s.store.pool != nil && acrossPasses.limit > 0
}

func (s *Scheduler) heldKey(revisionID, metricID string) string {
	return fmt.Sprintf("%p|%s|%s", s.store.pool, revisionID, metricID)
}

// heldSnapshot is the database's snapshot now and modelID's other
// generation; false where they cannot be read (before migration 211).
func (s *Scheduler) heldSnapshot(ctx context.Context, modelID string) (string, int64, bool) {
	var snap string
	var gen int64
	if err := s.store.pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text, runtime.other_generation($1::uuid)`, modelID).Scan(&snap, &gen); err != nil {
		return "", 0, false
	}
	return snap, gen, true
}

// earlierPassValues is metricID's values as an earlier pass read or wrote
// them, when nothing changed them since; nil otherwise.
func (s *Scheduler) earlierPassValues(ctx context.Context, modelID, revisionID, metricID string) map[string]float64 {
	if !s.keepsAcrossPasses() {
		return nil
	}
	key := s.heldKey(revisionID, metricID)
	e := acrossPasses.get(key)
	if e == nil {
		return nil
	}
	if time.Since(e.at) > heldMaxAge {
		acrossPasses.drop(key)
		return nil
	}
	var fresh bool
	if err := s.store.pool.QueryRow(ctx, `
		SELECT runtime.other_generation($1::uuid) = $5 AND NOT EXISTS (
			SELECT 1 FROM runtime.value_change
			WHERE model_id = $1::uuid AND metric_id = $3::uuid AND (revision_id = $2::uuid OR revision_id IS NULL)
			  AND txid >= pg_snapshot_xmin($4::pg_snapshot) AND NOT pg_visible_in_snapshot(txid, $4::pg_snapshot))`,
		modelID, revisionID, metricID, e.snap, e.gen).Scan(&fresh); err != nil || !fresh {
		acrossPasses.drop(key)
		return nil
	}
	return e.values
}

// keepAcrossPasses keeps values as metricID's, read or written at snap.
func (s *Scheduler) keepAcrossPasses(revisionID, metricID string, values map[string]float64, snap string, gen int64) {
	if !s.keepsAcrossPasses() || int64(len(values)) < heldMinCells || int64(len(values)) > acrossPasses.limit {
		return
	}
	acrossPasses.put(s.heldKey(revisionID, metricID), &heldEntry{values: values, snap: snap, gen: gen, at: time.Now()})
}

// keepWritten keeps values as what the pass just wrote for metricID: its
// write has committed, and the pass holds its revision's lock, so a
// snapshot taken now sees the write and nothing else of the metric's.
func (s *Scheduler) keepWritten(ctx context.Context, metricID string, values map[string]float64) {
	c := passCacheFrom(ctx)
	if c == nil || c.revisionID == "" || !s.keepsAcrossPasses() || int64(len(values)) < heldMinCells {
		return
	}
	snap, gen, ok := s.heldSnapshot(ctx, c.modelID)
	if !ok {
		return
	}
	s.keepAcrossPasses(c.revisionID, metricID, values, snap, gen)
}
