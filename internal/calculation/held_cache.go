package calculation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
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
var heldMinCells atomic.Int64 // 5000 (init); a test sets it while passes run

// heldMaxAge bounds how long a kept copy is served.
var heldMaxAge atomic.Int64 // a time.Duration: 20 minutes (init)

// heldDefaultCells bounds the cells kept, all metrics together;
// CALC_HELD_CACHE_CELLS sets it (0: nothing is kept).
const heldDefaultCells = 2_000_000

type heldEntry struct {
	values map[string]float64
	snap   string
	gen    int64
	at     time.Time
	// What renewHeld needs to bring the copy up to date on its own: the
	// scheduler (its pool) and what the copy is of.
	s                             *Scheduler
	modelID, revisionID, metricID string
	calculated                    bool
}

// heldRenewEvery: kept copies are checked against the change log and brought
// up to date this often (renewHeld), so one survives a quiet spell — before,
// a copy expired heldMaxAge after it was kept, and the first pass after 20
// quiet minutes read every stored value again (1.1 s of a Playground
// gateway's processor, 2026-12-16). Below heldMaxAge, and below the 30
// minutes the change log is kept, so a copy is never checked against a log
// that no longer reaches its snapshot.
var heldRenewEvery atomic.Int64 // a time.Duration: 10 minutes (init)

func init() {
	heldMinCells.Store(5000)
	heldMaxAge.Store(int64(20 * time.Minute))
	heldRenewEvery.Store(int64(10 * time.Minute))
}

var renewOnce sync.Once

// entries lists the kept copies, for renewHeld.
func (c *heldCache) entries() map[string]*heldEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]*heldEntry, len(c.byKey))
	for k, e := range c.byKey {
		out[k] = e
	}
	return out
}

// renewHeld brings every kept copy up to date every heldRenewEvery, for as
// long as the process runs; a copy that cannot be (its pool gone, a
// definition changed) is dropped.
func renewHeld() {
	for {
		time.Sleep(time.Duration(heldRenewEvery.Load()))
		renewHeldNow()
	}
}

// renewHeldNow is one round of renewHeld.
func renewHeldNow() {
	for key, e := range acrossPasses.entries() {
		if e.s == nil || time.Since(e.at) < time.Duration(heldRenewEvery.Load())/2 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		e.s.upToDate(ctx, key, e)
		cancel()
	}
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
// them, brought up to date; nil when they cannot be. Unchanged since, they are
// served as kept. Changed by writes the change log bounds — another gateway's
// pass, which a kept copy here never sees written (the Playground runs two;
// 2026-12-15) — only the cells those writes name are read again
// (refreshHeld); a definition change, an unbounded write or one naming more
// than heldRefreshCells cells drops the copy.
func (s *Scheduler) earlierPassValues(ctx context.Context, modelID, revisionID, metricID string, calculated bool) map[string]float64 {
	if !s.keepsAcrossPasses() {
		return nil
	}
	key := s.heldKey(revisionID, metricID)
	e := acrossPasses.get(key)
	if e == nil {
		return nil
	}
	return s.upToDate(ctx, key, e)
}

// upToDate is kept copy e brought up to date and kept again as of now — its
// age starts again — or nil, the copy dropped (earlierPassValues).
func (s *Scheduler) upToDate(ctx context.Context, key string, e *heldEntry) map[string]float64 {
	if time.Since(e.at) > time.Duration(heldMaxAge.Load()) {
		acrossPasses.drop(key)
		return nil
	}
	// The snapshot the refreshed copy holds at, taken before the changes are
	// read: one committed after it is seen as a change next time.
	snap, gen, ok := s.heldSnapshot(ctx, e.modelID)
	if !ok || gen != e.gen {
		acrossPasses.drop(key)
		return nil
	}
	rows, err := s.store.pool.Query(ctx, `
		SELECT scope::text FROM runtime.value_change
		WHERE model_id = $1::uuid AND metric_id = $3::uuid AND (revision_id = $2::uuid OR revision_id IS NULL)
		  AND txid >= pg_snapshot_xmin($4::pg_snapshot) AND NOT pg_visible_in_snapshot(txid, $4::pg_snapshot)`,
		e.modelID, e.revisionID, e.metricID, e.snap)
	if err != nil {
		acrossPasses.drop(key)
		return nil
	}
	var scopes []*string
	for rows.Next() {
		var sc *string
		if err := rows.Scan(&sc); err != nil {
			rows.Close()
			acrossPasses.drop(key)
			return nil
		}
		scopes = append(scopes, sc)
	}
	rows.Close()
	if rows.Err() != nil {
		acrossPasses.drop(key)
		return nil
	}
	values := e.values
	if len(scopes) > 0 {
		values = nil
		if e.calculated {
			values = s.refreshHeld(ctx, e.modelID, e.revisionID, e.metricID, e.values, scopes)
		}
		if values == nil {
			acrossPasses.drop(key)
			return nil
		}
	}
	next := *e
	next.values, next.snap, next.gen, next.at = values, snap, gen, time.Now()
	acrossPasses.put(key, &next)
	return values
}

// heldRefreshCells bounds the cells a kept copy reads again; beyond, it is
// dropped and the metric read whole.
const heldRefreshCells = 50_000

// refreshHeld is held with the cells scopes name read again: every key a
// scope's group spans (runtime.value_change, migration 211: per set of
// dimensions, the codes of each) is cleared from a copy of held and set to
// what the table holds there now. nil when a scope is unbounded or names too
// many cells, or a key holds more than one row.
func (s *Scheduler) refreshHeld(ctx context.Context, modelID, revisionID, metricID string, held map[string]float64, scopes []*string) map[string]float64 {
	keys := map[string]bool{}
	for _, raw := range scopes {
		if raw == nil {
			return nil // more rows than the log names
		}
		var groups []struct {
			Keys  []string            `json:"k"`
			Codes map[string][]string `json:"c"`
		}
		if json.Unmarshal([]byte(*raw), &groups) != nil {
			return nil
		}
		for _, g := range groups {
			n := 1
			for _, d := range g.Keys {
				n *= len(g.Codes[d])
				if n == 0 || len(keys)+n > heldRefreshCells {
					return nil
				}
			}
			combo := make(map[string]string, len(g.Keys))
			var walk func(i int)
			walk = func(i int) {
				if i == len(g.Keys) {
					keys[dimKey(combo)] = true
					return
				}
				d := g.Keys[i]
				for _, c := range g.Codes[d] {
					combo[d] = c
					walk(i + 1)
				}
				delete(combo, d)
			}
			walk(0)
		}
	}
	list := make([]string, 0, len(keys))
	for k := range keys {
		list = append(list, k)
	}
	now, dup, err := s.store.LoadCalcValuesAt(ctx, modelID, revisionID, metricID, list)
	if err != nil || dup {
		return nil
	}
	out := make(map[string]float64, len(held)+len(now))
	for k, v := range held {
		if !keys[k] {
			out[k] = v
		}
	}
	for k, v := range now {
		out[k] = v
	}
	return out
}

// keepAcrossPasses keeps values as metricID's, read or written at snap
// (calculated: its stored results, which a stale copy reads again in part).
func (s *Scheduler) keepAcrossPasses(modelID, revisionID, metricID string, calculated bool, values map[string]float64, snap string, gen int64) {
	if !s.keepsAcrossPasses() || int64(len(values)) < heldMinCells.Load() || int64(len(values)) > acrossPasses.limit {
		return
	}
	renewOnce.Do(func() { go renewHeld() })
	acrossPasses.put(s.heldKey(revisionID, metricID), &heldEntry{values: values, snap: snap, gen: gen, at: time.Now(),
		s: s, modelID: modelID, revisionID: revisionID, metricID: metricID, calculated: calculated})
}

// keepWritten keeps values as what the pass just wrote for metricID: its
// write has committed, and the pass holds its revision's lock, so a
// snapshot taken now sees the write and nothing else of the metric's.
func (s *Scheduler) keepWritten(ctx context.Context, metricID string, values map[string]float64) {
	c := passCacheFrom(ctx)
	if c == nil || c.revisionID == "" || !s.keepsAcrossPasses() || int64(len(values)) < heldMinCells.Load() {
		return
	}
	snap, gen, ok := s.heldSnapshot(ctx, c.modelID)
	if !ok {
		return
	}
	s.keepAcrossPasses(c.modelID, c.revisionID, metricID, true, values, snap, gen)
}
