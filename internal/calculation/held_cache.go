package calculation

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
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

// heldMinCells: smaller metrics are read again. It was 5,000: a read of a
// small metric is cheap, but a cost line's change read 120 of them, a round
// trip each (2026-12-16). Every metric is kept now.
var heldMinCells atomic.Int64 // 0 (init); a test sets it while passes run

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
	// checked is the pass that brought the copy up to date as it started
	// (checkHeld): its reads take the copy without checking it again.
	checked *passCache
	// text: the copy is of the metric's texts (texts), not its numbers.
	text  bool
	texts map[string]string
}

// size is the cells e holds.
func (e *heldEntry) size() int64 {
	if e.text {
		return int64(len(e.texts))
	}
	return int64(len(e.values))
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
	heldMinCells.Store(0)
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
	type rev struct {
		s                   *Scheduler
		modelID, revisionID string
	}
	due := map[string]rev{}
	for _, e := range acrossPasses.entries() {
		if e.s == nil || time.Since(e.at) < time.Duration(heldRenewEvery.Load())/2 {
			continue
		}
		due[e.s.heldPrefix(e.revisionID)] = rev{e.s, e.modelID, e.revisionID}
	}
	for _, r := range due {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r.s.checkHeld(ctx, r.modelID, r.revisionID, nil)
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
		c.cells -= e.size()
		delete(c.byKey, key)
	}
}

func (c *heldCache) put(key string, e *heldEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.byKey[key]; old != nil {
		c.cells -= old.size()
	} else {
		c.order = append(c.order, key)
	}
	c.byKey[key] = e
	c.cells += e.size()
	for c.cells > c.limit && len(c.order) > 0 {
		k := c.order[0]
		c.order = c.order[1:]
		if old := c.byKey[k]; old != nil {
			c.cells -= old.size()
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
	return s.heldPrefix(revisionID) + metricID
}

// heldPrefix begins the keys of revisionID's kept copies.
func (s *Scheduler) heldPrefix(revisionID string) string {
	return fmt.Sprintf("%p|%s|", s.store.pool, revisionID)
}

// dropPrefix drops the kept copies whose keys begin with prefix.
func (c *heldCache) dropPrefix(prefix string) {
	for k := range c.withPrefix(prefix) {
		c.drop(k)
	}
}

// withPrefix is the kept copies whose keys begin with prefix.
func (c *heldCache) withPrefix(prefix string) map[string]*heldEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]*heldEntry{}
	for k, e := range c.byKey {
		if strings.HasPrefix(k, prefix) {
			out[k] = e
		}
	}
	return out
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
	if c := passCacheFrom(ctx); c != nil && e.checked == c {
		return e.values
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
	out := withValuesAt(held, keys, now)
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
	if pw := passWritesOf(ctx, s.store.pool); pw != nil {
		pw.keep(metricID, values) // kept once the pass commits (keepCommitted)
		return
	}
	snap, gen, ok := s.heldSnapshot(ctx, c.modelID)
	if !ok {
		return
	}
	s.keepAcrossPasses(c.modelID, c.revisionID, metricID, true, values, snap, gen)
}

// keepCommitted keeps what pw's pass wrote, as of a snapshot taken after it
// committed: the pass still holds its revision's lock, and only passes write
// a calculated metric, so the snapshot sees its writes and nothing else of
// theirs.
func (s *Scheduler) keepCommitted(ctx context.Context, pw *passWrites) {
	pw.stateMu.Lock()
	written, writtenTexts := pw.written, pw.writtenTexts
	pw.written, pw.writtenTexts = map[string]map[string]float64{}, map[string]map[string]string{}
	pw.stateMu.Unlock()
	if len(written)+len(writtenTexts) == 0 || !s.keepsAcrossPasses() {
		return
	}
	snap, gen, ok := s.heldSnapshot(ctx, pw.modelID)
	if !ok {
		return
	}
	for id, values := range written {
		s.keepAcrossPasses(pw.modelID, pw.revID, id, true, values, snap, gen)
	}
	for id, texts := range writtenTexts {
		s.keepTextsAcrossPasses(pw.modelID, pw.revID, id, true, texts, snap, gen)
	}
}

// checkHeld brings every copy kept of revisionID's metrics up to date at
// once, as a pass starts (c, which then reads them unchecked), or as they
// are renewed (c nil): one statement finds what changed in all of them,
// where each read of a copy checked it with two of its own — 146 of the
// 685 statements of a cost line's change (2026-12-16). The cells changed
// are read again, every calculated metric's in one statement and each
// input's in one; a copy that cannot be brought up to date is dropped. The
// snapshot it takes is the one the pass's own reads are kept at.
func (s *Scheduler) checkHeld(ctx context.Context, modelID, revisionID string, c *passCache) {
	if !s.keepsAcrossPasses() {
		return
	}
	prefix := s.heldPrefix(revisionID)
	entries := acrossPasses.withPrefix(prefix)
	ids := make([]string, 0, len(entries))
	snaps := make([]string, 0, len(entries))
	for _, e := range entries {
		ids, snaps = append(ids, e.metricID), append(snaps, e.snap)
	}
	// And which dimensions' members changed since the kept definitions'
	// snapshot (kept_defs.go), when there are some.
	defsSnap := ""
	if v, ok := keptDefinitions.Load(prefix); ok {
		defsSnap = v.(*keptDefs).snap
	}
	var snap string
	var gen int64
	var raw, dimsRaw []byte
	err := s.store.pool.QueryRow(ctx, `
		WITH e AS (SELECT * FROM unnest($3::uuid[], $4::text[]) AS e(metric_id, snap))
		SELECT pg_current_snapshot()::text, runtime.other_generation($1::uuid),
		  COALESCE((SELECT json_agg(json_build_array(v.metric_id::text, v.scope::text))
		    FROM runtime.value_change v JOIN e ON e.metric_id = v.metric_id
		    WHERE v.model_id = $1::uuid AND (v.revision_id = $2::uuid OR v.revision_id IS NULL)
		      AND v.txid >= (SELECT min(pg_snapshot_xmin(e.snap::pg_snapshot)) FROM e)
		      AND v.txid >= pg_snapshot_xmin(e.snap::pg_snapshot)
		      AND NOT pg_visible_in_snapshot(v.txid, e.snap::pg_snapshot)), '[]'),
		  CASE WHEN $5::text = '' THEN NULL ELSE COALESCE((SELECT json_agg(DISTINCT mc.dimension_id::text)
		    FROM runtime.member_change mc
		    WHERE mc.model_id = $1::uuid AND mc.txid >= pg_snapshot_xmin(NULLIF($5::text, '')::pg_snapshot)
		      AND NOT pg_visible_in_snapshot(mc.txid, NULLIF($5::text, '')::pg_snapshot)), '[]') END`,
		modelID, revisionID, ids, snaps, defsSnap).Scan(&snap, &gen, &raw, &dimsRaw)
	if err != nil {
		for k := range entries {
			acrossPasses.drop(k)
		}
		return
	}
	if c != nil {
		var dims []string
		checked := dimsRaw != nil && json.Unmarshal(dimsRaw, &dims) == nil
		c.mu.Lock()
		c.snap, c.gen, c.snapped = snap, gen, true
		c.dimsChecked, c.dimsChanged = checked, dims
		c.mu.Unlock()
	}
	if len(entries) == 0 {
		return
	}
	var pairs [][2]*string
	if json.Unmarshal(raw, &pairs) != nil {
		for k := range entries {
			acrossPasses.drop(k)
		}
		return
	}
	changed := map[string][]*string{} // metric ID → the scopes of its changes
	for _, p := range pairs {
		if p[0] != nil {
			changed[*p[0]] = append(changed[*p[0]], p[1]) // nil: every cell of the metric
		}
	}
	// The calculated metrics' changed cells, read in one statement.
	calcKeys := map[string]map[string]bool{}
	for _, e := range entries {
		if scopes := changed[e.metricID]; len(scopes) > 0 && e.calculated && !e.text && e.gen == gen {
			if keys, ok := scopeKeys(scopes); ok {
				calcKeys[e.metricID] = keys
			}
		}
	}
	calcNow, calcOK := s.loadCalcCellsAt(ctx, modelID, revisionID, calcKeys)
	now := time.Now()
	for k, e := range entries {
		if e.gen != gen {
			acrossPasses.drop(k)
			continue
		}
		if e.text {
			s.checkHeldTexts(ctx, k, e, changed[e.metricID], snap, gen, now, c)
			continue
		}
		values := e.values
		if scopes := changed[e.metricID]; len(scopes) > 0 {
			values = nil
			if keys, ok := calcKeys[e.metricID]; ok && calcOK {
				values = mergeCells(e.values, keys, calcNow[e.metricID])
			} else if !e.calculated {
				if keys, ok := scopeKeys(scopes); ok {
					list := make([]string, 0, len(keys))
					for key := range keys {
						list = append(list, key)
					}
					if at, err := s.store.LoadInputValuesAt(ctx, modelID, revisionID, e.metricID, list); err == nil {
						values = mergeCells(e.values, keys, at)
					}
				}
			}
			if values == nil {
				acrossPasses.drop(k)
				continue
			}
		}
		next := *e
		next.values, next.snap, next.gen, next.at, next.checked = values, snap, gen, now, c
		acrossPasses.put(k, &next)
	}
}

// scopeKeys is every key (dimKey) the change scopes span; false when one is
// unbounded or they span more than heldRefreshCells.
func scopeKeys(scopes []*string) (map[string]bool, bool) {
	keys := map[string]bool{}
	for _, raw := range scopes {
		if raw == nil {
			return nil, false
		}
		var groups []struct {
			Keys  []string            `json:"k"`
			Codes map[string][]string `json:"c"`
		}
		if json.Unmarshal([]byte(*raw), &groups) != nil {
			return nil, false
		}
		for _, g := range groups {
			n := 1
			for _, d := range g.Keys {
				n *= len(g.Codes[d])
				if n == 0 || len(keys)+n > heldRefreshCells {
					return nil, false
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
	return keys, true
}

// mergeCells is held with keys cleared and set to now's values there.
func mergeCells(held map[string]float64, keys map[string]bool, now map[string]float64) map[string]float64 {
	out := withValuesAt(held, keys, now)
	shareKeyCoordsChecked(out, held)
	return out
}

// loadCalcCellsAt is the stored results of each metric at its keys, in one
// statement; false when it cannot be read, or a key holds more than one row.
func (s *Scheduler) loadCalcCellsAt(ctx context.Context, modelID, revisionID string, keys map[string]map[string]bool) (map[string]map[string]float64, bool) {
	if len(keys) == 0 {
		return nil, true
	}
	var metrics, list []string
	for m, ks := range keys {
		for k := range ks {
			metrics, list = append(metrics, m), append(list, k)
		}
	}
	rows, err := s.store.pool.Query(ctx, `
		SELECT c.metric_id::text, c.dim_members::text, c.value
		FROM unnest($3::uuid[], $4::text[]) AS u(m, k)
		JOIN runtime.calc_result c ON c.model_id = $1::uuid AND c.revision_id = $2::uuid
		  AND c.metric_id = u.m AND c.dim_members = u.k::jsonb`,
		pgx.QueryExecModeCacheDescribe, modelID, revisionID, metrics, list)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	out := map[string]map[string]float64{}
	for rows.Next() {
		var m, raw string
		var v float64
		if rows.Scan(&m, &raw, &v) != nil {
			return nil, false
		}
		k, ok := keyOf(raw)
		if !ok {
			return nil, false
		}
		if out[m] == nil {
			out[m] = map[string]float64{}
		}
		if _, dup := out[m][k]; dup {
			return nil, false
		}
		out[m][k] = v
	}
	return out, rows.Err() == nil
}

// textKey keys the kept copy of metricID's texts.
func (s *Scheduler) textKey(revisionID, metricID string) string {
	return s.heldKey(revisionID, metricID) + "|text"
}

// checkHeldTexts is checkHeld for a copy of texts: the cells the scopes
// name are read again.
func (s *Scheduler) checkHeldTexts(ctx context.Context, k string, e *heldEntry, scopes []*string, snap string, gen int64, now time.Time, c *passCache) {
	texts := e.texts
	if len(scopes) > 0 {
		texts = nil
		if keys, ok := scopeKeys(scopes); ok {
			list := make([]string, 0, len(keys))
			for key := range keys {
				list = append(list, key)
			}
			load := s.store.LoadInputTextsAt
			if e.calculated {
				load = s.store.LoadCalcTextsAt
			}
			if at, err := load(ctx, e.modelID, e.revisionID, e.metricID, list); err == nil {
				texts = make(map[string]string, len(e.texts)+len(at))
				for key, t := range e.texts {
					if !keys[key] {
						texts[key] = t
					}
				}
				for key, t := range at {
					texts[key] = t
				}
			}
		}
		if texts == nil {
			acrossPasses.drop(k)
			return
		}
	}
	next := *e
	next.texts, next.snap, next.gen, next.at, next.checked = texts, snap, gen, now, c
	acrossPasses.put(k, &next)
}

// earlierPassTexts is metricID's texts as an earlier pass read or wrote
// them, when this pass brought them up to date (checkHeld); nil otherwise.
func (s *Scheduler) earlierPassTexts(ctx context.Context, revisionID, metricID string) map[string]string {
	c := passCacheFrom(ctx)
	if !s.keepsAcrossPasses() || c == nil {
		return nil
	}
	if e := acrossPasses.get(s.textKey(revisionID, metricID)); e != nil && e.checked == c {
		return e.texts
	}
	return nil
}

// keepTextsAcrossPasses is keepAcrossPasses for metricID's texts.
func (s *Scheduler) keepTextsAcrossPasses(modelID, revisionID, metricID string, calculated bool, texts map[string]string, snap string, gen int64) {
	if !s.keepsAcrossPasses() || texts == nil || int64(len(texts)) > acrossPasses.limit {
		return
	}
	renewOnce.Do(func() { go renewHeld() })
	acrossPasses.put(s.textKey(revisionID, metricID), &heldEntry{text: true, texts: texts, snap: snap, gen: gen, at: time.Now(),
		s: s, modelID: modelID, revisionID: revisionID, metricID: metricID, calculated: calculated})
}

// keepWrittenTexts is keepWritten for a calculated metric's texts.
func (s *Scheduler) keepWrittenTexts(ctx context.Context, metricID string, texts map[string]string) {
	c := passCacheFrom(ctx)
	if c == nil || c.revisionID == "" || !s.keepsAcrossPasses() {
		return
	}
	if pw := passWritesOf(ctx, s.store.pool); pw != nil {
		pw.keepTexts(metricID, texts)
		return
	}
	snap, gen, ok := s.heldSnapshot(ctx, c.modelID)
	if !ok {
		return
	}
	s.keepTextsAcrossPasses(c.modelID, c.revisionID, metricID, true, texts, snap, gen)
}

// withValuesAt is held with its values at keys replaced by now's: a key
// now lacks is gone. A copy of held's table, then the keys, not a map built
// key by key (maps.Clone).
func withValuesAt(held map[string]float64, keys map[string]bool, now map[string]float64) map[string]float64 {
	out := maps.Clone(held)
	if out == nil {
		out = make(map[string]float64, len(now))
	}
	for k := range keys {
		delete(out, k)
	}
	for k, v := range now {
		out[k] = v
	}
	return out
}
