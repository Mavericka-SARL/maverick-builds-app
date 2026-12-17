// Package readmem keeps what reads of a model look up — its definitions, the
// people and access they are read under, its workflows' state, its members —
// in the gateway's memory, so a dashboard's read asks the database whether
// anything changed instead of asking it everything again.
//
// A full read of a KPI tile made 53 statements and a poll answered 304 made
// 15 (development programmes, 2026-12-16): who is asking, three times; their
// administration tiers, four times; the model's dimensions, metrics, total
// rules, labels and picklists; each workflow lock's members and their labels,
// four times each. A records read loaded its table's definition 25 times. On
// the Playground every statement is a round trip through PgBouncer to
// another node.
//
// Two memories:
//
//   - Once: within one read (WithRequest), a lookup asked again with the same
//     key is answered from the first. It lives as long as the request and
//     cannot be out of date by more than the request is.
//
//   - Defs, Shape and Members: across reads of one model, in one database. A
//     read takes the model's stamp first (Stamp): its other generation
//     (migration 211: definitions, people, access, workflows — everything but
//     values, members and records) and the dimensions whose members changed
//     since the last stamp (runtime.member_change), and of those the ones
//     changed other than in their properties alone (migration 214: a member
//     added, deleted, renamed, moved). A definition kept at the same other
//     generation is served; a Shape answer (codes, labels, parents) also needs
//     no change but in properties since on the dimensions it names, a Members
//     answer none at all: a cost line's quantity edited leaves every lock's
//     members and labels kept. All are read again at least every maxAge,
//     inside the 30 minutes after which member changes are pruned.
//
// The stamp is taken before anything kept is loaded, as a read's ETag is
// (read_etag.go): a change committing meanwhile may be in an answer kept
// under the older stamp, which only reads it again; never the other way
// round. An answer is kept only when it was read straight from a pool
// (autocommit, each statement its own snapshot): one read through a
// transaction — the AI plan check's rolled-back dry run, a write's own — may
// hold what the generation does not count, and is never kept.
package readmem

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// maxAge bounds how long a kept answer is served: the read ETags' bucket
// (gateway readTagBucket), well inside the 30 minutes member changes are
// kept for.
const maxAge = 10 * time.Minute

// Bounds on what is kept: answers per model, and models.
const (
	maxEntriesPerModel = 4000
	maxModels          = 2000
)

// ── within one read ─────────────────────────────────────────────────────────

type reqKey struct{}

type request struct {
	mu     sync.Mutex
	once   map[string]*entry
	stamps map[string]*stamp // database|model → this read's stamp of it
}

type entry struct {
	done chan struct{}
	val  any
	err  error
}

// WithRequest gives ctx a memory for one read. Only for a request that
// changes nothing it looks up (a GET, a records query): a write must see
// its own changes.
func WithRequest(ctx context.Context) context.Context {
	if requestFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, reqKey{}, &request{once: map[string]*entry{}, stamps: map[string]*stamp{}})
}

func requestFrom(ctx context.Context) *request {
	r, _ := ctx.Value(reqKey{}).(*request)
	return r
}

// Once is load's answer for key, read once per request in the routed
// database; each caller gets its own copy (clone, nil when the answer is not
// changed by callers). Without a request memory it is load().
func Once[T any](ctx context.Context, key string, load func() (T, error), clone func(T) T) (T, error) {
	r := requestFrom(ctx)
	if r == nil {
		return load()
	}
	key = tenantdb.TenantFrom(ctx) + "\x00" + key
	r.mu.Lock()
	e, ok := r.once[key]
	if !ok {
		e = &entry{done: make(chan struct{})}
		r.once[key] = e
	}
	r.mu.Unlock()
	if !ok {
		e.val, e.err = load()
		if e.err != nil {
			r.mu.Lock()
			delete(r.once, key) // a failure is not kept
			r.mu.Unlock()
		}
		close(e.done)
		return give[T](e, clone)
	}
	select {
	case <-e.done:
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
	if e.err != nil {
		return load()
	}
	return give[T](e, clone)
}

// OnceOn is Once for a lookup read from q, kept only when q is a pool: a
// lookup through a transaction sees that transaction's own changes, which a
// read of the same key through the pool must not be answered with.
func OnceOn[T any](ctx context.Context, q any, key string, load func() (T, error), clone func(T) T) (T, error) {
	if _, pool := q.(*pgxpool.Pool); !pool {
		return load()
	}
	return Once(ctx, key, load, clone)
}

func give[T any](e *entry, clone func(T) T) (T, error) {
	v, _ := e.val.(T)
	if e.err != nil {
		return v, e.err
	}
	if clone != nil {
		return clone(v), nil
	}
	return v, nil
}

// ── across reads of a model ─────────────────────────────────────────────────

// model is what is kept of one model in one database.
type model struct {
	mu sync.Mutex
	// snap is the snapshot member changes are known up to ("" none yet),
	// synced when it was read.
	snap   string
	synced time.Time
	// epoch is bumped when member changes are not known (the first stamp,
	// or one after maxAge without any): every member answer is read again.
	epoch uint64
	// anyMember is bumped at every member change of the model, dims per
	// dimension; anyShape and shape at every change other than in properties
	// alone. The maps are replaced, never changed: a stamp holds them.
	anyMember, anyShape uint64
	dims, shape         map[string]uint64
	entries             map[string]*kept
}

// What a kept answer follows besides the other generation.
const (
	followDefs    = iota
	followShape   // members' codes, labels, parents
	followMembers // members, properties too
)

type kept struct {
	entry
	gen    int64
	epoch  uint64
	follow int
	dims   []string // the dimensions whose members it depends on; none: any
	vers   []uint64
	anyV   uint64
	at     time.Time
}

type stamp struct {
	key                 string
	gen                 int64
	epoch               uint64
	anyMember, anyShape uint64
	dims, shape         map[string]uint64
}

// versions are st's counters a follow reads.
func (st *stamp) versions(follow int) (uint64, map[string]uint64) {
	if follow == followShape {
		return st.anyShape, st.shape
	}
	return st.anyMember, st.dims
}

var (
	modelsMu sync.Mutex
	models   = map[string]*model{}
)

func modelKey(db, modelID string) string { return db + "|" + modelID }

func modelOf(key string, create bool) *model {
	modelsMu.Lock()
	defer modelsMu.Unlock()
	m := models[key]
	if m == nil && create {
		if len(models) >= maxModels { // forget the least recently stamped
			var oldest string
			var at time.Time
			for k, o := range models {
				o.mu.Lock()
				oat := o.synced
				o.mu.Unlock()
				if oldest == "" || oat.Before(at) {
					oldest, at = k, oat
				}
			}
			delete(models, oldest)
		}
		m = &model{dims: map[string]uint64{}, shape: map[string]uint64{}, entries: map[string]*kept{}}
		models[key] = m
	}
	return m
}

// Since is the snapshot modelID's member changes are known up to in ctx's
// database: the stamp reads the dimensions whose members changed in
// transactions it does not see. "" when none is known, or it is too old to
// trust (pruned changes): the stamp then reads none, and every member answer
// is read again.
func Since(ctx context.Context, modelID string) string {
	m := modelOf(modelKey(tenantdb.TenantFrom(ctx), modelID), false)
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.snap == "" || time.Since(m.synced) > maxAge {
		return ""
	}
	return m.snap
}

// Stamp records a read's stamp of modelID in ctx's database: its other
// generation gen and snapshot snap, read in one statement with the
// dimensions whose members changed in transactions since does not see
// (since as Since returned it; "" when it named none), and of those the ones
// changed other than in their properties alone (moved). What the read looks
// up afterwards through Defs, Shape and Members is kept under it. Without a
// request memory (WithRequest) nothing is recorded or kept.
func Stamp(ctx context.Context, modelID string, gen int64, snap, since string, changed, moved []string) {
	r := requestFrom(ctx)
	if r == nil || modelID == "" || snap == "" {
		return
	}
	key := modelKey(tenantdb.TenantFrom(ctx), modelID)
	m := modelOf(key, true)
	m.mu.Lock()
	if since == "" {
		m.epoch++
	}
	if len(changed) > 0 {
		m.dims = bumped(m.dims, changed)
		m.anyMember++
	}
	if len(moved) > 0 {
		m.shape = bumped(m.shape, moved)
		m.anyShape++
	}
	m.snap, m.synced = snap, time.Now()
	st := &stamp{key: key, gen: gen, epoch: m.epoch, anyMember: m.anyMember, anyShape: m.anyShape, dims: m.dims, shape: m.shape}
	m.mu.Unlock()
	r.mu.Lock()
	r.stamps[key] = st
	r.mu.Unlock()
}

// bumped is vers with each of dims one higher.
func bumped(vers map[string]uint64, dims []string) map[string]uint64 {
	next := make(map[string]uint64, len(vers)+len(dims))
	for d, v := range vers {
		next[d] = v
	}
	for _, d := range dims {
		next[d]++
	}
	return next
}

func stampOf(ctx context.Context, modelID string) *stamp {
	r := requestFrom(ctx)
	if r == nil || modelID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stamps[modelKey(tenantdb.TenantFrom(ctx), modelID)]
}

// Stamped reports whether this read has stamped modelID (Stamp).
func Stamped(ctx context.Context, modelID string) bool { return stampOf(ctx, modelID) != nil }

// Defs is load's answer for kind and args, a lookup of modelID's definitions,
// people, access or workflows (anything runtime.other_generation counts),
// read from q: kept across reads while the model's other generation is
// unchanged. Unkept (Once) without this read's stamp of modelID, or when q is
// not a pool.
func Defs[T any](ctx context.Context, q any, modelID, kind string, args []string, load func() (T, error), clone func(T) T) (T, error) {
	return keep(ctx, q, modelID, followDefs, nil, kind, args, load, clone)
}

// DefsFound is Defs for a lookup that learns its model only from what it
// reads (a table's definition by its id): load returns the answer and the
// model it belongs to. The answer is kept under this read's stamp of that
// model, served while its other generation is unchanged; one of a model the
// read has not stamped is read once per read (Once), never kept.
func DefsFound[T any](ctx context.Context, q any, kind string, args []string, load func() (T, string, error), clone func(T) T) (T, error) {
	key := "found\x00" + kind + "\x00" + strings.Join(args, "\x00")
	if _, pool := q.(*pgxpool.Pool); !pool {
		v, _, err := load()
		return v, err
	}
	r := requestFrom(ctx)
	if r == nil {
		v, _, err := load()
		return v, err
	}
	db := tenantdb.TenantFrom(ctx)
	r.mu.Lock()
	stamps := make([]*stamp, 0, len(r.stamps))
	for _, st := range r.stamps {
		if strings.HasPrefix(st.key, db+"|") {
			stamps = append(stamps, st)
		}
	}
	r.mu.Unlock()
	now := time.Now()
	for _, st := range stamps { // kept under a model this read stamped
		m := modelOf(st.key, false)
		if m == nil {
			continue
		}
		m.mu.Lock()
		e, ok := m.entries[key]
		m.mu.Unlock()
		if ok && e.fits(st, followDefs, nil, now) {
			select {
			case <-e.done:
			case <-ctx.Done():
				var zero T
				return zero, ctx.Err()
			}
			if e.err == nil {
				return give[T](&e.entry, clone)
			}
		}
	}
	type found struct {
		v     T
		model string
	}
	// Kept only when loaded here, after the stamp of its model: an answer this
	// read loaded before stamping (a records read's own table) may predate a
	// change the stamp counts.
	ran := false
	f, err := Once(ctx, key, func() (found, error) {
		ran = true
		v, model, err := load()
		return found{v, model}, err
	}, nil)
	if err != nil {
		return f.v, err
	}
	var st *stamp
	if ran {
		for _, s := range stamps {
			if s.key == modelKey(db, f.model) {
				st = s
			}
		}
	}
	if st != nil {
		m := modelOf(st.key, true)
		e := &kept{entry: entry{done: make(chan struct{}), val: f.v}, gen: st.gen, follow: followDefs, at: now}
		close(e.done)
		m.mu.Lock()
		if len(m.entries) < maxEntriesPerModel {
			m.entries[key] = e
		}
		m.mu.Unlock()
	}
	if clone != nil {
		return clone(f.v), nil
	}
	return f.v, nil
}

// Shape is Defs for a lookup that also reads the codes, labels, parents or
// formulas — anything but the properties — of members of dims (none: of any
// dimension of the model): kept while none of them was added, deleted,
// renamed or moved either.
func Shape[T any](ctx context.Context, q any, modelID string, dims []string, kind string, args []string, load func() (T, error), clone func(T) T) (T, error) {
	return keep(ctx, q, modelID, followShape, dims, kind, args, load, clone)
}

// Members is Shape for a lookup that reads members' properties too: kept
// while no member of dims (none: of any dimension) changed at all.
func Members[T any](ctx context.Context, q any, modelID string, dims []string, kind string, args []string, load func() (T, error), clone func(T) T) (T, error) {
	return keep(ctx, q, modelID, followMembers, dims, kind, args, load, clone)
}

func keep[T any](ctx context.Context, q any, modelID string, follow int, dims []string, kind string, args []string, load func() (T, error), clone func(T) T) (T, error) {
	key := kind + "\x00" + strings.Join(args, "\x00")
	st := stampOf(ctx, modelID)
	if _, pool := q.(*pgxpool.Pool); st == nil || !pool {
		if !pool {
			return load()
		}
		return Once(ctx, modelID+"\x00"+key, load, clone)
	}
	m := modelOf(st.key, true)
	now := time.Now()
	m.mu.Lock()
	if e, ok := m.entries[key]; ok && e.fits(st, follow, dims, now) {
		m.mu.Unlock()
		select {
		case <-e.done:
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
		if e.err == nil {
			return give[T](&e.entry, clone)
		}
		return load()
	}
	e := &kept{entry: entry{done: make(chan struct{})}, gen: st.gen, epoch: st.epoch, follow: follow, at: now}
	if follow != followDefs {
		anyV, vers := st.versions(follow)
		e.anyV = anyV
		if len(dims) > 0 {
			e.dims = append([]string(nil), dims...)
			e.vers = make([]uint64, len(dims))
			for i, d := range dims {
				e.vers[i] = vers[d]
			}
		}
	}
	if len(m.entries) >= maxEntriesPerModel {
		for k, o := range m.entries {
			if now.Sub(o.at) > maxAge || o.gen != st.gen {
				delete(m.entries, k)
			}
		}
		if len(m.entries) >= maxEntriesPerModel {
			m.entries = map[string]*kept{}
		}
	}
	m.entries[key] = e
	m.mu.Unlock()

	e.val, e.err = load()
	if e.err != nil {
		m.mu.Lock()
		if m.entries[key] == e {
			delete(m.entries, key) // a failure is not kept
		}
		m.mu.Unlock()
	}
	close(e.done)
	return give[T](&e.entry, clone)
}

// MembersEach is Members for a lookup answered dimension by dimension: each
// of dims is kept on its own, following its own members and those of the
// dimensions follow names for it (a member's parent in another dimension),
// and those not kept are loaded together (load is given them and answers
// each). A cost line's quantity edited reads its own dimension's members
// again, not the model's other 2,700.
func MembersEach[T any](ctx context.Context, q any, modelID, kind string, dims []string, follow map[string][]string, load func(missing []string) (map[string]T, error), clone func(T) T) (map[string]T, error) {
	st := stampOf(ctx, modelID)
	if _, pool := q.(*pgxpool.Pool); st == nil || !pool || len(dims) == 0 {
		return load(dims)
	}
	m := modelOf(st.key, true)
	now := time.Now()
	out := make(map[string]T, len(dims))
	var waits []*kept
	var waitDims, missing []string
	var mine []*kept
	m.mu.Lock()
	for _, d := range dims {
		key := kind + "\x00" + d
		on := append([]string{d}, follow[d]...)
		if e, ok := m.entries[key]; ok && e.fits(st, followMembers, on, now) {
			waits, waitDims = append(waits, e), append(waitDims, d)
			continue
		}
		vers := make([]uint64, len(on))
		for i, f := range on {
			vers[i] = st.dims[f]
		}
		e := &kept{entry: entry{done: make(chan struct{})}, gen: st.gen, epoch: st.epoch, follow: followMembers, at: now,
			dims: on, vers: vers, anyV: st.anyMember}
		m.entries[key] = e
		missing, mine = append(missing, d), append(mine, e)
	}
	m.mu.Unlock()

	if len(missing) > 0 {
		got, err := load(missing)
		m.mu.Lock()
		for i, d := range missing {
			e := mine[i]
			if err != nil {
				e.err = err
			} else {
				e.val = got[d]
			}
			if err != nil && m.entries[kind+"\x00"+d] == e {
				delete(m.entries, kind+"\x00"+d)
			}
		}
		m.mu.Unlock()
		for _, e := range mine {
			close(e.done)
		}
		if err != nil {
			return nil, err
		}
		for _, d := range missing {
			v, ok := got[d]
			if !ok {
				continue
			}
			if clone != nil {
				v = clone(v)
			}
			out[d] = v
		}
	}
	var again []string
	for i, e := range waits {
		select {
		case <-e.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if e.err != nil {
			again = append(again, waitDims[i])
			continue
		}
		v, ok := e.val.(T)
		if !ok {
			continue // the dimension had no answer (no members)
		}
		if clone != nil {
			v = clone(v)
		}
		out[waitDims[i]] = v
	}
	if len(again) > 0 { // the first asker failed: read on our own
		got, err := load(again)
		if err != nil {
			return nil, err
		}
		for d, v := range got {
			out[d] = v
		}
	}
	return out, nil
}

// fits reports whether e answers a lookup under st now.
func (e *kept) fits(st *stamp, follow int, dims []string, now time.Time) bool {
	if e.gen != st.gen || now.Sub(e.at) > maxAge || e.follow != follow {
		return false
	}
	if follow == followDefs {
		return true
	}
	if e.epoch != st.epoch {
		return false
	}
	anyV, vers := st.versions(follow)
	if len(dims) == 0 { // any member of the model
		return len(e.dims) == 0 && e.anyV == anyV
	}
	if len(e.dims) != len(dims) {
		return false
	}
	for i, d := range dims {
		if e.dims[i] != d || e.vers[i] != vers[d] {
			return false
		}
	}
	return true
}

// forget drops everything kept (tests).
func forget() {
	modelsMu.Lock()
	models = map[string]*model{}
	modelsMu.Unlock()
}

// CloneMap and CloneSlice are clones for answers callers may change.
func CloneMap[K comparable, V any](m map[K]V) map[K]V { return maps.Clone(m) }

// CloneSlice: see CloneMap.
func CloneSlice[T any](s []T) []T { return slices.Clone(s) }
