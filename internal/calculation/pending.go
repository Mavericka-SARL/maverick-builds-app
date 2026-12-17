package calculation

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/pkg/dbx"
)

// A write that answers before its dependents are recalculated leaves the
// revision waiting for a pass: runtime.revision_recalc_state counts the
// recalculations asked for and those finished, and a grid read reports the
// gap (recalc_pending) so the console marks calculated cells as about to
// change. One definition for every writer that recalculates after
// answering: the gateway's cell writes and imports, and record postings in
// the gateway and the connector worker (internal/recordpost).

// RequestRecalc records that revisionID awaits one more recalculation and
// returns its number, for RecalcFinished.
func RequestRecalc(ctx context.Context, db dbx.DB, revisionID string) (int64, error) {
	return RequestRecalcScoped(ctx, db, revisionID, nil)
}

// RequestRecalcAwaitingPlan is RequestRecalc for a write that cannot name
// its cells (a member's properties, a record kept as a member): the request
// reaches no grid read until the pass answering it publishes its plan
// (planPublisher), or the posting naming what it posted narrows it
// (NarrowRecalc). As the whole revision, every dashboard of the model showed
// "recalculating" from each save until its pass started — with 50 people
// saving, nearly all the time (2026-12-15).
func RequestRecalcAwaitingPlan(ctx context.Context, db dbx.DB, revisionID string) (int64, error) {
	return RequestRecalcScoped(ctx, db, revisionID, []byte("[]"))
}

// RequestRecalcScoped is RequestRecalc naming what the write asking for it
// wrote (runtime.recalc_request, migration 211): scope is a JSON list of the
// cells per metric ([{"m": metric id, "g": [{"k": [dimension ids], "c":
// {dimension id: [codes]}}]}]), so a grid read reports the recalculation
// only where it can reach what the read shows; nil is the whole revision.
func RequestRecalcScoped(ctx context.Context, db dbx.DB, revisionID string, scope []byte) (int64, error) {
	var arg any
	if len(scope) > 0 {
		arg = string(scope)
	}
	var seq int64
	err := db.QueryRow(ctx, `
		WITH s AS (
			INSERT INTO runtime.revision_recalc_state (revision_id, requested, updated_at) VALUES ($1::uuid, 1, now())
			ON CONFLICT (revision_id) DO UPDATE SET requested = runtime.revision_recalc_state.requested + 1, updated_at = now()
			RETURNING requested),
		r AS (INSERT INTO runtime.recalc_request (revision_id, seq, scope) SELECT $1::uuid, requested, $2::jsonb FROM s)
		SELECT requested FROM s`, revisionID, arg).Scan(&seq)
	return seq, err
}

// RecalcFinished records recalculation seq of revisionID finished, and every
// request up to it with it: a pass covers what was asked before it.
func RecalcFinished(ctx context.Context, db dbx.DB, revisionID string, seq int64) error {
	_, err := db.Exec(ctx, `
		WITH u AS (
			UPDATE runtime.revision_recalc_state SET done = GREATEST(done, $2), updated_at = now()
			WHERE revision_id = $1::uuid RETURNING done)
		DELETE FROM runtime.recalc_request r USING u WHERE r.revision_id = $1::uuid AND r.seq <= u.done`, revisionID, seq)
	return err
}

// PendingScope is one pending recalculation's scope (nil: the revision),
// and whether it is its pass's own plan (NarrowRecalcPlanned) rather than
// the cells its write wrote.
type PendingScope struct {
	Scope   []byte
	Planned bool
}

// PendingScopes reports whether revisionID has a recalculation still to land
// (RecalcPending) and the scopes of the requests not yet finished. Pending
// with no request listed (one asked before migration 211) is the whole
// revision: scopes holds a nil one.
func PendingScopes(ctx context.Context, db dbx.DB, revisionID string) (bool, []PendingScope, error) {
	rows, err := db.Query(ctx, `
		SELECT s.requested > s.done AND s.updated_at > now() - $2::interval, r.seq, r.scope::text, coalesce(r.planned, false)
		FROM runtime.revision_recalc_state s
		LEFT JOIN runtime.recalc_request r ON r.revision_id = s.revision_id AND r.seq > s.done
		WHERE s.revision_id = $1::uuid`, revisionID, recalcStaleAfter)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	pending := false
	var scopes []PendingScope
	listed := 0
	for rows.Next() {
		var p, planned bool
		var seq *int64
		var scope *string
		if err := rows.Scan(&p, &seq, &scope, &planned); err != nil {
			return false, nil, err
		}
		pending = p
		if seq == nil {
			continue
		}
		listed++
		ps := PendingScope{Planned: planned}
		if scope != nil {
			ps.Scope = []byte(*scope)
		}
		scopes = append(scopes, ps)
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	if !pending {
		return false, nil, nil
	}
	if listed == 0 {
		scopes = append(scopes, PendingScope{})
	}
	return true, scopes, nil
}

// pendingRecalcKey carries, in a context, the pending recalculation a write
// asked for per revision (WithPendingRecalc).
type pendingRecalcKey struct{}

// WithPendingRecalc is ctx naming seq as revisionID's pending recalculation
// asked for by the write recalculating under ctx: the pass answering for it
// publishes its plan on it (Scheduler.publishPlan).
func WithPendingRecalc(ctx context.Context, revisionID string, seq int64) context.Context {
	prev, _ := ctx.Value(pendingRecalcKey{}).(map[string]int64)
	next := make(map[string]int64, len(prev)+1)
	for k, v := range prev {
		next[k] = v
	}
	next[revisionID] = seq
	return context.WithValue(ctx, pendingRecalcKey{}, next)
}

func pendingRecalcFrom(ctx context.Context, revisionID string) (int64, bool) {
	m, _ := ctx.Value(pendingRecalcKey{}).(map[string]int64)
	seq, ok := m[revisionID]
	return seq, ok
}

// NarrowRecalcPlanned publishes a pass's plan on pending request seq of
// revisionID: scope lists, per metric the pass may write, the members of
// each dimension it bounds ({"m": id, "b": {dimension id: [codes]}}), or
// every cell ({"m": id, "all": true}).
func NarrowRecalcPlanned(ctx context.Context, db dbx.DB, revisionID string, seq int64, scope []byte) error {
	if len(scope) == 0 {
		return nil
	}
	_, err := db.Exec(ctx, `UPDATE runtime.recalc_request SET scope = $3::jsonb, planned = true WHERE revision_id = $1::uuid AND seq = $2`,
		revisionID, seq, string(scope))
	return err
}

// plannedEntry is one metric of a pass's published plan: the members it
// may write per dimension it bounds (Box), every cell (All), or not known
// yet (Unknown: a guess of every cell until it runs).
type plannedEntry struct {
	Metric  string              `json:"m"`
	Box     map[string][]string `json:"b,omitempty"`
	All     bool                `json:"all,omitempty"`
	Unknown bool                `json:"unknown,omitempty"`
}

// planPublisher publishes a pass's plan on the pending requests it answers
// for (runtime.recalc_request): as its first component finishes, then again
// as it finishes others, at most every planRepublish, each time narrower — a metric
// finished changed what it recorded, not what it might have. A grid read
// then reports the pass only where its plan reaches what the read shows: a
// cost line's quantity first plans every project's figures (a SUMIFS over
// the cost lines starts everywhere), then, its SUMIFS done, the one project.
//
// It publishes on a goroutine of its own, one publish at a time, so a
// component finishing does not wait for it: each publish works out every
// metric's region and writes it on each request (4.7 ms on average, about
// six a pass, 20 people saving), and the component's dependents waited for
// it to start; a component finishing meanwhile waited for its lock as well
// (2026-12-16). The pass ends once its last publish has (close).
type planPublisher struct {
	s          *Scheduler
	ctx        context.Context
	revisionID string
	requests   []int64
	inc        *incremental
	components []metricformula.Component

	mu       sync.Mutex
	finished map[string]bool
	last     time.Time
	guessed  int // the unknown entries of the plan last published

	sent    string        // the plan last published (the publishing goroutine's)
	kick    chan struct{} // a publish asked for; asks while one runs become one
	stopped chan struct{} // closed once the publishing goroutine has ended
}

// planRepublish bounds how often a pass publishes its plan again; while the
// plan last published guesses metrics (unknown: every cell), planNarrow does
// — each guess marks every read of the metric recalculating, and 50 people
// saving kept every dashboard recalculating through the first 300 ms of each
// pass (2026-12-15).
const (
	planRepublish = 300 * time.Millisecond
	planNarrow    = 20 * time.Millisecond
)

func (s *Scheduler) newPlanPublisher(ctx context.Context, revisionID string, requests []int64, inc *incremental, components []metricformula.Component) *planPublisher {
	if len(requests) == 0 || s.store == nil || s.store.db == nil {
		return nil
	}
	p := &planPublisher{s: s, ctx: context.WithoutCancel(ctx), revisionID: revisionID, requests: requests, inc: inc,
		components: components, finished: map[string]bool{}, kick: make(chan struct{}, 1), stopped: make(chan struct{})}
	go p.run()
	return p
}

// done records comp finished, and asks for the narrower plan when it is due.
func (p *planPublisher) done(comp metricformula.Component) {
	if p == nil {
		return
	}
	p.mu.Lock()
	for _, id := range comp.Members {
		p.finished[id] = true
	}
	due := p.dueLocked()
	p.mu.Unlock()
	if due {
		select {
		case p.kick <- struct{}{}:
		default: // one is asked for already
		}
	}
}

// dueLocked reports whether the plan is to be published again; p.mu is held.
func (p *planPublisher) dueLocked() bool {
	since := time.Since(p.last)
	return since >= planRepublish || (p.guessed > 0 && since >= planNarrow)
}

// run publishes each plan asked for that is still due once its turn comes.
func (p *planPublisher) run() {
	defer close(p.stopped)
	for range p.kick {
		p.mu.Lock()
		due := p.dueLocked()
		p.mu.Unlock()
		if due {
			p.publish()
		}
	}
}

// close ends the publishing once the last plan asked for is published.
func (p *planPublisher) close() {
	if p == nil {
		return
	}
	close(p.kick)
	<-p.stopped
}

// publish publishes the plan as it stands.
func (p *planPublisher) publish() {
	p.mu.Lock()
	finished := make(map[string]bool, len(p.finished))
	for id := range p.finished {
		finished[id] = true
	}
	p.mu.Unlock()
	regions, unknown := p.inc.planned(p.components, finished)
	if regions == nil {
		// A pass not following cells: its requests are the whole revision,
		// one asked as awaiting its plan too (RequestRecalcAwaitingPlan) — as
		// asked, not as a plan: a read worked out shows it recalculating, a
		// poll is not answered in full on it (a guess, like an unknown metric).
		if p.sent != "whole" {
			p.sent = "whole"
			for _, seq := range p.requests {
				if _, err := p.s.store.db.Exec(p.ctx, `UPDATE runtime.recalc_request SET scope = NULL, planned = false
					WHERE revision_id = $1::uuid AND seq = $2`, p.revisionID, seq); err != nil {
					p.s.log.Warn().Err(err).Str("revision", p.revisionID).Msg("publish a pass's plan")
				}
			}
		}
		return
	}
	entries := make([]plannedEntry, 0, len(regions)+len(unknown))
	ids := make([]string, 0, len(regions)+len(unknown))
	for id := range regions {
		ids = append(ids, id)
	}
	for id := range unknown {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if unknown[id] {
			entries = append(entries, plannedEntry{Metric: id, Unknown: true})
			continue
		}
		r := regions[id]
		if r == nil {
			continue
		}
		if r.unbounded() {
			entries = append(entries, plannedEntry{Metric: id, All: true})
			continue
		}
		box := make(map[string][]string, len(r.bound))
		for d, codes := range r.bound {
			list := make([]string, 0, len(codes))
			for c := range codes {
				list = append(list, c)
			}
			slices.Sort(list)
			box[d] = list
		}
		entries = append(entries, plannedEntry{Metric: id, Box: box})
	}
	b, err := json.Marshal(entries)
	p.mu.Lock()
	p.last = time.Now()
	if err == nil && string(b) != p.sent {
		p.guessed = len(unknown)
	}
	p.mu.Unlock()
	if err != nil || string(b) == p.sent {
		return
	}
	p.sent = string(b)
	for _, seq := range p.requests {
		if err := NarrowRecalcPlanned(p.ctx, p.s.store.db, p.revisionID, seq, b); err != nil {
			p.s.log.Warn().Err(err).Str("revision", p.revisionID).Msg("publish a pass's plan")
		}
	}
}

// recalcStaleAfter: a pending mark older than this is a pass that died with
// its process, not one still running (as the gateway reads it).
const recalcStaleAfter = "15 minutes"

// RecalcPending reports whether revisionID has a recalculation still to
// land: one requested and not finished, marked within recalcStaleAfter.
func RecalcPending(ctx context.Context, db dbx.DB, revisionID string) bool {
	var pending bool
	_ = db.QueryRow(ctx, `
		SELECT requested > done AND updated_at > now() - $2::interval
		FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, revisionID, recalcStaleAfter).Scan(&pending)
	return pending
}

// NarrowRecalc names what pending request seq of revisionID will recalculate
// once the writer knows it (a record posting, after it posted): scope as
// RequestRecalcScoped's.
func NarrowRecalc(ctx context.Context, db dbx.DB, revisionID string, seq int64, scope []byte) error {
	if len(scope) == 0 {
		return nil
	}
	_, err := db.Exec(ctx, `UPDATE runtime.recalc_request SET scope = $3::jsonb WHERE revision_id = $1::uuid AND seq = $2`,
		revisionID, seq, string(scope))
	return err
}

// recalcScopeGroup is one group of a recalculation's scope: cells naming the
// same dimensions, and the member codes they name.
type recalcScopeGroup struct {
	Keys  []string            `json:"k"`
	Codes map[string][]string `json:"c"`
}

type recalcScopeEntry struct {
	Metric string             `json:"m"`
	Groups []recalcScopeGroup `json:"g"`
}

// CellsScope is the scope of a recalculation following cells (and of whole
// metrics, every cell of theirs): per metric, its cells grouped by the
// dimensions they name. An empty list: nothing to recalculate.
func CellsScope(cells []ChangedCell, wholeMetrics []string) []byte {
	type group struct {
		keys  []string
		codes map[string]map[string]bool
	}
	byMetric := map[string]map[string]*group{}
	var order []string
	for _, c := range cells {
		keys := make([]string, 0, len(c.Combo))
		for d := range c.Combo {
			keys = append(keys, d)
		}
		slices.Sort(keys)
		ks := strings.Join(keys, ",")
		groups := byMetric[c.MetricID]
		if groups == nil {
			groups = map[string]*group{}
			byMetric[c.MetricID] = groups
			order = append(order, c.MetricID)
		}
		g := groups[ks]
		if g == nil {
			g = &group{keys: keys, codes: map[string]map[string]bool{}}
			groups[ks] = g
		}
		for d, code := range c.Combo {
			if g.codes[d] == nil {
				g.codes[d] = map[string]bool{}
			}
			g.codes[d][code] = true
		}
	}
	out := make([]recalcScopeEntry, 0, len(order)+len(wholeMetrics))
	for _, id := range wholeMetrics {
		out = append(out, recalcScopeEntry{Metric: id}) // no group: every cell
	}
	for _, id := range order {
		e := recalcScopeEntry{Metric: id}
		ks := make([]string, 0, len(byMetric[id]))
		for k := range byMetric[id] {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		for _, k := range ks {
			g := byMetric[id][k]
			cg := recalcScopeGroup{Keys: g.keys, Codes: map[string][]string{}}
			for d, set := range g.codes {
				for code := range set {
					cg.Codes[d] = append(cg.Codes[d], code)
				}
				slices.Sort(cg.Codes[d])
			}
			e.Groups = append(e.Groups, cg)
		}
		out = append(out, e)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}
