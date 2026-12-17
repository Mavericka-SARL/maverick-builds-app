package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/readmem"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// A grid read's poll is answered 304 while nothing it answers for changed
// (read_etag.go). Until migration 211 "anything" was one count per model, so
// one product manager's typed cell made every grid widget of the model work
// its read out again: the other 49 managers' widgets, pinned to their own
// products, redid their reads at every save anyone made (owner, 2026-12-15:
// "other product managers are not affected by change").
//
// A grid read's tag now names two things:
//
//   - the model's other generation (runtime.other_generation): definitions,
//     members, people, access, workflow, the records that decide who edits a
//     member. Any of those answers every read afresh, as before;
//   - the database's snapshot when the tag was taken. A poll sending the tag
//     back is answered 304 unless a value or result written since — a
//     runtime.value_change row the snapshot does not see — is one the read
//     answers for: a metric it shows, or one their formulas read, at a member
//     it reads (gridChangeScope). A change committing after the snapshot is
//     never missed, whatever the order transactions commit in.
//
// What a read answers for is worked out by the read itself (it knows the
// metrics, the pins and the members it loads) and kept here by its tag's
// hash, so a poll can be judged without working the read out. The gateway
// runs as more than one replica: a poll reaching a replica that has not seen
// the read is answered in full there, once.
//
// The read's "recalculating" flag is narrowed the same way (gridRecalcPending):
// a pass asked for by a write names the cells written (runtime.recalc_request),
// and a read reports it only where those cells can reach what it shows.

// changeGroup is a group of written rows naming the same dimensions: the
// dimension ids, and per dimension the member codes written (migration 211).
type changeGroup struct {
	Keys  []string            `json:"k"`
	Codes map[string][]string `json:"c"`
}

// pendingEntry is one metric's part of a pending recalculation's scope: the
// cells its write wrote (Groups), or, once its pass has started, the cells
// the pass may write (Box, the members per dimension it bounds; All, every
// cell) — calculation.CellsScope and calculation.publishPlan.
type pendingEntry struct {
	Metric  string              `json:"m"`
	Groups  []changeGroup       `json:"g"`
	Box     map[string][]string `json:"b"`
	All     bool                `json:"all"`
	Unknown bool                `json:"unknown"`
}

// gridChangeScope is what a grid read's answer depends on among the values
// and results of its revision.
type gridChangeScope struct {
	revisionID string
	// all: every metric (a model-wide read, a meta read).
	all bool
	// metrics are the metrics the answer reads, with their dimensions: those
	// it shows and every metric their formulas read (readsClosure).
	metrics map[string][]string
	// dimsOf are every metric's dimensions (for all).
	dimsOf map[string][]string
	// covered are the member codes the answer reads per narrowed dimension
	// (a pin's subtree, a followed axis's members); a dimension absent is
	// read at every member.
	covered map[string]map[string]bool
	// whole are the metrics the answer reads whole whatever the narrowing:
	// a calculated metric's total from its '{}' row in an unpinned read, or
	// what a metric worked out at the read reads across members. along are
	// the dimensions a metric is read along at every member (a time offset
	// of one worked out).
	whole map[string]bool
	along map[string]map[string]bool
	// For the recalculating flag: chain is every metric the shown ones are
	// worked out from, at any depth (a pending pass reaches a stored metric
	// through its formulas); crossDims the dimensions some formula among them
	// reads across members (time offsets along time), crossAll every
	// dimension (LOOKUP, the criteria functions, PARENT, a dimensional read).
	chain     map[string][]string
	crossAll  bool
	crossDims map[string]bool
	// For member changes (runtime.member_change): showsMembers, the answer
	// carries the dimensions' members (a meta or full read); dimsRead, the
	// dimensions its metrics are on or its formulas name.
	showsMembers bool
	dimsRead     map[string]bool
	// memberDims, when not nil, are the only dimensions whose member
	// changes the answer shows: a meta read's own (outline: none). A
	// dimension's entry is the member properties whose changes it shows,
	// nil any change (memberDimsOf).
	memberDims map[string]map[string]bool
}

// gridScopeIn is what a grid read knows of its answer when it writes it.
type gridScopeIn struct {
	revisionID string
	everything bool     // every metric at every member (meta reads, model-wide reads)
	targets    []string // the metrics the answer carries values for
	allMetrics []metricRow
	metricDims map[string][]string
	// pinned are the pinned members' subtrees (and the child dimensions a pin
	// reaches); narrowed the members a followed axis reads in an unpinned read.
	pinned   map[string]map[string]bool
	narrowed map[string][]string
	allDims  []gridDimension
	// A pinned read either serves its metrics as stored where a row holds
	// them (servedPath, loadServedReads: served lists them) and works the
	// rest out from what they read, loaded whole; or, for a reader with
	// hidden members, works everything out (loadScopedReads).
	servedPath bool
	served     map[string]bool
	// showsMembers: the answer carries the dimensions and their members;
	// memberDims, when not nil, which dimensions' (memberDimsOf).
	showsMembers bool
	memberDims   map[string]map[string]bool
	// noValues: the answer carries no value (a meta read).
	noValues bool
}

func buildGridChangeScope(in gridScopeIn) *gridChangeScope {
	if in.noValues {
		// A description of the model: definitions and members, no value.
		return &gridChangeScope{revisionID: in.revisionID, metrics: map[string][]string{}, chain: map[string][]string{},
			covered: map[string]map[string]bool{}, whole: map[string]bool{}, along: map[string]map[string]bool{},
			crossDims: map[string]bool{}, dimsRead: map[string]bool{}, showsMembers: true, memberDims: in.memberDims}
	}
	s := &gridChangeScope{revisionID: in.revisionID, all: in.everything, dimsOf: in.metricDims,
		metrics: map[string][]string{}, covered: map[string]map[string]bool{}, whole: map[string]bool{},
		along: map[string]map[string]bool{}, crossDims: map[string]bool{}}
	timeDims := map[string]bool{}
	for _, d := range in.allDims {
		if d.DimensionType == "time" {
			timeDims[d.ID] = true
		}
	}
	byID := make(map[string]*metricRow, len(in.allMetrics))
	for i := range in.allMetrics {
		byID[in.allMetrics[i].ID] = &in.allMetrics[i]
	}
	// reach: the metrics the answer reads; whole among them those it reads
	// at every member, whatever it shows.
	reach := map[string]bool{}
	for _, id := range in.targets {
		reach[id] = true
	}
	switch {
	case in.everything:
		for id := range byID {
			reach[id] = true
		}
	case len(in.pinned) > 0 && in.servedPath:
		// As loadServedReads: a calculated metric with no stored row at the
		// scope is worked out from what it reads, loaded whole.
		var rest []string
		for _, id := range in.targets {
			if m := byID[id]; m != nil && !m.IsInput && m.Formula != nil && m.Format != metricformula.FormatText && !in.served[id] {
				rest = append(rest, id)
			}
		}
		if len(rest) > 0 {
			s.workedOut(readsClosure(rest, in.allMetrics), rest, byID, timeDims, reach)
		}
	case len(in.pinned) > 0:
		// A reader with hidden members: every metric worked out from what it
		// reads.
		s.workedOut(readsClosure(in.targets, in.allMetrics), in.targets, byID, timeDims, reach)
	default:
		// Unpinned: the stored rows of the metrics shown, and a rate's
		// operands, whose ratio its totals are (ratioTotals,
		// addParentDimensionCells).
		queue := slices.Clone(in.targets)
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			m := byID[id]
			if m == nil {
				continue
			}
			for _, op := range rateOperands(*m) {
				if !reach[op] {
					reach[op] = true
					queue = append(queue, op)
				}
			}
		}
	}
	for id := range reach {
		s.metrics[id] = in.metricDims[id]
	}
	for d, codes := range in.pinned {
		s.covered[d] = codes
	}
	if len(in.pinned) == 0 && len(in.narrowed) > 0 {
		for d, codes := range in.narrowed {
			set := make(map[string]bool, len(codes))
			for _, c := range codes {
				set[c] = true
			}
			s.covered[d] = set
		}
		// An unpinned read's calculated totals are their '{}' rows: whole.
		for id := range reach {
			if m := byID[id]; m != nil && !m.IsInput {
				s.whole[id] = true
			}
		}
	}
	var chain map[string]bool
	if in.everything {
		chain = reach
	} else {
		chain = readsClosure(in.targets, in.allMetrics)
		for _, id := range in.targets {
			chain[id] = true
		}
	}
	s.chain = make(map[string][]string, len(chain))
	for id := range chain {
		s.chain[id] = in.metricDims[id]
	}
	s.crossAll, s.crossDims = readsAcross(chain, byID, timeDims)
	s.showsMembers = in.showsMembers
	s.dimsRead = map[string]bool{}
	dimByName := make(map[string]string, len(in.allDims))
	for _, d := range in.allDims {
		dimByName[strings.ToUpper(d.Name)] = d.ID
	}
	for id, dims := range s.metrics {
		for _, d := range dims {
			s.dimsRead[d] = true
		}
		m := byID[id]
		if m == nil || m.Formula == nil || *m.Formula == "" {
			continue
		}
		an, err := formula.Analyze(*m.Formula)
		if err != nil {
			s.showsMembers = true // a formula it cannot read: any member counts
			continue
		}
		names := slices.Clone(an.DimensionArgs)
		for _, p := range an.PropertyRefs {
			names = append(names, p.Dim)
		}
		for _, c := range an.CellDims {
			names = append(names, c.Dim)
		}
		for _, r := range an.References {
			names = append(names, r.Name)
		}
		for _, n := range names {
			if d, ok := dimByName[strings.ToUpper(n)]; ok {
				s.dimsRead[d] = true
			}
		}
	}
	return s
}

// touchesMembers reports whether a change to dimID's members can change the
// read's answer.
// props are the member properties a change was limited to (only they
// changed, on members kept as they were), nil any change.
func (s *gridChangeScope) touchesMembers(dimID string, props []string) bool {
	if s.memberDims != nil {
		want, followed := s.memberDims[dimID]
		if !followed {
			return false
		}
		if want == nil || props == nil {
			return true
		}
		for _, p := range props {
			if want[p] {
				return true
			}
		}
		return false
	}
	if s.all || s.showsMembers || s.dimsRead[dimID] {
		return true
	}
	_, narrowed := s.covered[dimID]
	return narrowed
}

// workedOut records metrics a read works out at its members (ids) and what
// they read (closure): read at the members the read shows unless a formula
// among them reads across members — every member then — or offsets time —
// every period.
func (s *gridChangeScope) workedOut(closure map[string]bool, ids []string, byID map[string]*metricRow, timeDims, reach map[string]bool) {
	set := make(map[string]bool, len(closure)+len(ids))
	for id := range closure {
		set[id] = true
	}
	for _, id := range ids {
		set[id] = true
	}
	all, dims := readsAcross(set, byID, timeDims)
	for id := range set {
		reach[id] = true
		if all {
			s.whole[id] = true
		} else if len(dims) > 0 {
			s.along[id] = dims
		}
	}
}

// readsAcross reports whether a formula among ids reads across members:
// every dimension (LOOKUP, the criteria functions, PARENT, a dimensional
// read, one that does not parse), or the time dimensions (a time offset).
func readsAcross(ids map[string]bool, byID map[string]*metricRow, timeDims map[string]bool) (bool, map[string]bool) {
	dims := map[string]bool{}
	for id := range ids {
		m := byID[id]
		if m == nil || m.IsInput || m.Formula == nil || *m.Formula == "" {
			continue
		}
		an, err := formula.Analyze(*m.Formula)
		if err != nil || an.ServedFromRows || len(an.DimensionalCalls) > 0 || len(an.DimensionArgs) > 0 || len(an.RangeNames) > 0 {
			return true, nil
		}
		timeOffset := an.UsesTimeSeries || len(an.TimeSums) > 0
		for _, ref := range an.References {
			if ref.Dimensional {
				return true, nil
			}
			if ref.MinTimeOffset != 0 || ref.MaxTimeOffset != 0 || ref.UnboundedPast || ref.UnboundedFuture {
				timeOffset = true
			}
		}
		if timeOffset {
			for d := range timeDims {
				dims[d] = true
			}
		}
	}
	return false, dims
}

// touches reports whether a change to metricID — scope its groups, nil
// every cell — can change the read's answer.
func (s *gridChangeScope) touches(metricID string, scope []byte) bool {
	dims, in := s.metrics[metricID]
	if !in {
		if !s.all {
			return false
		}
		dims = s.dimsOf[metricID]
	}
	if len(scope) == 0 || s.whole[metricID] || len(s.covered) == 0 {
		return true
	}
	var groups []changeGroup
	if json.Unmarshal(scope, &groups) != nil || len(groups) == 0 {
		return true
	}
	for _, g := range groups {
		if g.reaches(dims, s.covered, s.along[metricID]) {
			return true
		}
	}
	return false
}

// reachesPending reports whether a pending recalculation asked with scope
// (nil: the revision) can change what the read shows. A planned scope (its
// pass's plan) lists every metric the pass may write: it reaches the read
// where a metric the read reads is planned at members it reads. A write's
// cells reach it through the formulas the shown metrics are worked out from
// (chain), across members where one of them reads across.
func (s *gridChangeScope) reachesPending(scope []byte, planned, polling bool) bool {
	if len(scope) == 0 {
		return true
	}
	var entries []pendingEntry
	if json.Unmarshal(scope, &entries) != nil {
		return true
	}
	if planned {
		for _, e := range entries {
			if s.plannedReaches(e, polling) {
				return true
			}
		}
		return false
	}
	for _, e := range entries {
		dims, in := s.chain[e.Metric]
		if !in {
			if !s.all {
				continue
			}
			dims = s.dimsOf[e.Metric]
		}
		if s.crossAll || len(s.covered) == 0 || len(e.Groups) == 0 {
			return true
		}
		for _, g := range e.Groups {
			if g.reaches(dims, s.covered, s.crossDims) {
				return true
			}
		}
	}
	return false
}

// plannedReaches reports whether a pass planning e can change what the read
// reads: e's metric is one it reads, and on every dimension the read narrows
// and e bounds, a member e plans is one the read reads. A metric the plan
// does not know yet reaches a read being worked out (its figure may be
// interim), never a poll: a guess does not answer a poll in full.
func (s *gridChangeScope) plannedReaches(e pendingEntry, polling bool) bool {
	dims, in := s.metrics[e.Metric]
	if !in {
		if !s.all {
			return false
		}
		dims = s.dimsOf[e.Metric]
	}
	if e.Unknown {
		return !polling
	}
	if e.All || s.whole[e.Metric] || len(s.covered) == 0 {
		return true
	}
	for _, d := range dims {
		cov, narrowed := s.covered[d]
		codes, bounded := e.Box[d]
		if !narrowed || !bounded || s.along[e.Metric][d] {
			continue
		}
		hit := false
		for _, c := range codes {
			if cov[c] {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// reaches reports whether rows of a metric on dims, written as g, lie where
// covered reads, a dimension in skip being read at every member. A row not
// naming a narrowed dimension of its metric is a total over it, which a
// narrowed read does not read.
func (g changeGroup) reaches(dims []string, covered map[string]map[string]bool, skip map[string]bool) bool {
	for _, d := range dims {
		cov, narrowed := covered[d]
		if !narrowed || skip[d] {
			continue
		}
		if !slices.Contains(g.Keys, d) {
			return false
		}
		hit := false
		for _, c := range g.Codes[d] {
			if cov[c] {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// ── the tag ────────────────────────────────────────────────────────────────

// gridTagState is the model's other generation and the database's snapshot,
// read together; false where they cannot be read (a database not migrated).
// The same statement reads which dimensions' members changed since this
// gateway's last stamp of the model, and stamps the read with all three: what
// it looks up afterwards is kept in memory under it (internal/readmem).
func (h *handler) gridTagState(ctx context.Context, modelID string) (int64, string, bool) {
	if modelID == "" {
		return 0, "", false
	}
	var gen int64
	var snap string
	var changed, moved []string
	since := readmem.Since(ctx, modelID)
	var sinceArg *string
	if since != "" {
		sinceArg = &since
	}
	if err := h.db.For(ctx).QueryRow(ctx, `
		WITH c AS (
		    SELECT c.dimension_id::text AS dim, c.props IS NULL AS moved FROM runtime.member_change c
		    WHERE c.model_id = $1::uuid AND c.txid >= pg_snapshot_xmin($2::text::pg_snapshot)
		      AND NOT pg_visible_in_snapshot(c.txid, $2::text::pg_snapshot))
		SELECT runtime.other_generation($1::uuid), pg_current_snapshot()::text,
		       ARRAY(SELECT DISTINCT dim FROM c), ARRAY(SELECT DISTINCT dim FROM c WHERE moved)`,
		modelID, sinceArg).Scan(&gen, &snap, &changed, &moved); err != nil {
		return 0, "", false
	}
	// A snapshot listing very many transactions in progress is cut to its
	// lowest: every transaction from it on counts as unseen, which only
	// answers a poll in full that could have been a 304.
	if len(snap) > 400 {
		xmin, _, _ := strings.Cut(snap, ":")
		snap = xmin + ":" + xmin + ":"
	}
	readmem.Stamp(ctx, modelID, gen, snap, since, changed, moved)
	return gen, snap, true
}

// gridTagHash is readTagWith's tag over the other generation: everything a
// grid read's answer depends on except the values and results.
func (h *handler) gridTagHash(ctx context.Context, act *actor, modelID string, r *http.Request, gen int64) string {
	roles := slices.Clone(act.Roles)
	slices.Sort(roles)
	parts := []string{
		"grid/2",
		executableTag(),
		strconv.FormatInt(gen, 10),
		strconv.FormatInt(time.Now().UTC().Truncate(readTagBucket).Unix(), 10),
		tenantdb.TenantFrom(ctx),
		act.UserID, act.CustomerID, strings.Join(roles, ","),
		strconv.FormatBool(act.onControl), strconv.FormatBool(act.platformWide),
		modelID,
		r.URL.Path, r.URL.Query().Encode(),
		r.Header.Get("X-App-Id"), r.Header.Get("X-Model-Id"),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// gridTag is the ETag of hash at snap.
func gridTag(hash, snap string) string {
	return `W/"` + hash + "~" + snap + `"`
}

// gridTagRecalculating is the tag of an answer still recalculating: a poll
// sending it back is answered 304 while the read is still recalculating and
// nothing it shows was written meanwhile — the same answer, flag and all —
// instead of being worked out again every 250 ms while the console waits
// (50 people on one model, 2026-12-15).
func gridTagRecalculating(hash, snap string) string {
	return `W/"` + hash + "~" + snap + "~p" + `"`
}

// sentTag is one tag an If-None-Match header names: its hash, the snapshot
// it was made at, and whether its answer was recalculating.
type sentTag struct {
	hash, snap    string
	recalculating bool
}

// gridTagsSent are the tags an If-None-Match header names.
func gridTagsSent(header string) []sentTag {
	var out []sentTag
	for _, t := range strings.Split(header, ",") {
		t = strings.Trim(strings.TrimPrefix(strings.TrimSpace(t), "W/"), `"`)
		hash, snap, ok := strings.Cut(t, "~")
		if !ok || hash == "" || snap == "" {
			continue
		}
		snap, p := strings.CutSuffix(snap, "~p")
		if snap != "" {
			out = append(out, sentTag{hash: hash, snap: snap, recalculating: p})
		}
	}
	return out
}

// gridUnchanged tags a grid read and answers a poll 304 when nothing it
// answers for changed since the tag it sends. Returns whether it answered,
// and the tag's hash, for keepGridScope once the read is worked out ("" when
// the read takes no tag).
func (h *handler) gridUnchanged(w http.ResponseWriter, r *http.Request, act *actor, modelID string) (bool, string) {
	if act == nil {
		return false, ""
	}
	ctx := r.Context()
	gen, snap, ok := h.gridTagState(ctx, modelID)
	if !ok {
		return false, ""
	}
	hash := h.gridTagHash(ctx, act, modelID, r, gen)
	w.Header().Set("ETag", gridTag(hash, snap))
	// The answer is the reader's own, and kept by the console in memory
	// (api.getGrid), not in the browser's cache on disk.
	w.Header().Set("Cache-Control", "private, no-store")
	for _, sent := range gridTagsSent(r.Header.Get("If-None-Match")) {
		if sent.hash != hash {
			continue
		}
		scope := gridScopes.get(hash)
		if scope == nil || h.valuesChangedSince(ctx, modelID, scope, sent.snap) {
			break
		}
		if sent.recalculating {
			// The answer sent was recalculating: the same while it still is.
			if !h.gridRecalcPending(ctx, scope.revisionID, scope) {
				break
			}
			w.Header().Set("ETag", gridTagRecalculating(hash, snap))
		} else if h.plannedPassReaches(ctx, scope) {
			break
		}
		w.WriteHeader(http.StatusNotModified)
		return true, hash
	}
	return false, hash
}

// valuesChangedSince reports whether a value or result written in a
// transaction snap does not see is one scope's read answers for. Any doubt
// (an error, a snapshot it cannot read) is a change.
func (h *handler) valuesChangedSince(ctx context.Context, modelID string, scope *gridChangeScope, snap string) bool {
	if h.membersChangedSince(ctx, modelID, scope, snap) {
		return true
	}
	q := `SELECT metric_id::text, scope::text FROM runtime.value_change
		WHERE model_id = $1::uuid AND txid >= pg_snapshot_xmin($2::pg_snapshot)
		  AND NOT pg_visible_in_snapshot(txid, $2::pg_snapshot)`
	args := []any{modelID, snap}
	if scope.revisionID != "" {
		args = append(args, scope.revisionID)
		q += ` AND (revision_id IS NULL OR revision_id = $3::uuid)`
	}
	if !scope.all {
		ids := make([]string, 0, len(scope.metrics))
		for id := range scope.metrics {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return false
		}
		args = append(args, ids)
		q += ` AND metric_id = ANY($` + strconv.Itoa(len(args)) + `::uuid[])`
	}
	rows, err := h.db.For(ctx).Query(ctx, q, args...)
	if err != nil {
		return true
	}
	defer rows.Close()
	for rows.Next() {
		var metricID string
		var raw *string
		if err := rows.Scan(&metricID, &raw); err != nil {
			return true
		}
		var sc []byte
		if raw != nil {
			sc = []byte(*raw)
		}
		if scope.touches(metricID, sc) {
			return true
		}
	}
	return rows.Err() != nil
}

// membersChangedSince reports whether members changed, in a transaction snap
// does not see, on a dimension scope's read involves.
func (h *handler) membersChangedSince(ctx context.Context, modelID string, scope *gridChangeScope, snap string) bool {
	rows, err := h.db.For(ctx).Query(ctx, `SELECT dimension_id::text, props FROM runtime.member_change
		WHERE model_id = $1::uuid AND txid >= pg_snapshot_xmin($2::pg_snapshot)
		  AND NOT pg_visible_in_snapshot(txid, $2::pg_snapshot)`, modelID, snap)
	if err != nil {
		return true
	}
	defer rows.Close()
	for rows.Next() {
		var dimID string
		var props []string
		if err := rows.Scan(&dimID, &props); err != nil || scope.touchesMembers(dimID, props) {
			return true
		}
	}
	return rows.Err() != nil
}

// keepGridScope finishes a read's tag once its answer is worked out: the
// scope is kept for the polls that send the tag back. An answer still
// recalculating takes the recalculating tag (gridTagRecalculating): its polls
// are worked out again once something it shows is written or the
// recalculation ends, to see it land.
func (h *handler) keepGridScope(w http.ResponseWriter, hash string, scope *gridChangeScope, recalculating bool) {
	if hash == "" {
		return
	}
	if recalculating {
		tag := w.Header().Get("ETag")
		if _, snap, ok := strings.Cut(strings.Trim(strings.TrimPrefix(tag, "W/"), `"`), "~"); ok && snap != "" {
			w.Header().Set("ETag", gridTagRecalculating(hash, snap))
		} else {
			w.Header().Del("ETag")
			return
		}
	}
	gridScopes.put(hash, scope)
}

// showsNoValue reports whether the read answers no value: a description of
// the model, never recalculating — not even under a pass of the whole
// revision.
func (s *gridChangeScope) showsNoValue() bool {
	return !s.all && len(s.metrics) == 0 && len(s.chain) == 0
}

// gridRecalcPending is the read's recalculating flag: a pass of its revision
// still to land that can reach what scope reads. Without a scope, or where
// the requests cannot be read, any pass of the revision.
func (h *handler) gridRecalcPending(ctx context.Context, revisionID string, scope *gridChangeScope) bool {
	if scope == nil {
		return h.recalcPending(ctx, revisionID)
	}
	if scope.showsNoValue() {
		return false
	}
	pending, scopes, err := calculation.PendingScopes(ctx, h.db.For(ctx), revisionID)
	if err != nil {
		return h.recalcPending(ctx, revisionID)
	}
	if !pending {
		return false
	}
	for _, sc := range scopes {
		if scope.reachesPending(sc.Scope, sc.Planned, false) {
			return true
		}
	}
	return false
}

// plannedPassReaches reports whether a pass of the revision has published a
// plan reaching what scope reads: a poll whose values are unchanged is then
// answered in full, to show the read recalculating. A request whose pass has
// not started (its write's cells only) does not: the plan follows in
// moments, and a read the pass cannot reach is never marked.
func (h *handler) plannedPassReaches(ctx context.Context, scope *gridChangeScope) bool {
	if scope.revisionID == "" || scope.showsNoValue() {
		return false
	}
	pending, scopes, err := calculation.PendingScopes(ctx, h.db.For(ctx), scope.revisionID)
	if err != nil || !pending {
		return false
	}
	for _, sc := range scopes {
		if sc.Planned && scope.reachesPending(sc.Scope, true, true) {
			return true
		}
	}
	return false
}

// pendingScopeOf is the scope of a recalculation asked for by writing cells
// (calculation.RequestRecalcScoped, calculation.CellsScope). nil — the whole
// revision — when a coordinate does not parse.
func pendingScopeOf(cells []preparedCell) []byte {
	changed := make([]calculation.ChangedCell, 0, len(cells))
	for _, c := range cells {
		var combo map[string]string
		if err := json.Unmarshal([]byte(c.dimMembers), &combo); err != nil {
			return nil
		}
		changed = append(changed, calculation.ChangedCell{MetricID: c.metricID, Combo: combo})
	}
	return calculation.CellsScope(changed, nil)
}

// ── the scopes kept ────────────────────────────────────────────────────────

// gridScopeCap bounds the scopes kept: a dashboard's widgets each keep one
// per reader and request, renewed every readTagBucket.
const gridScopeCap = 20000

type gridScopeStore struct {
	mu    sync.Mutex
	byTag map[string]*gridChangeScope
	order []string
}

var gridScopes = &gridScopeStore{byTag: map[string]*gridChangeScope{}}

func (g *gridScopeStore) get(hash string) *gridChangeScope {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.byTag[hash]
}

func (g *gridScopeStore) put(hash string, s *gridChangeScope) {
	if s == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, had := g.byTag[hash]; !had {
		g.order = append(g.order, hash)
	}
	g.byTag[hash] = s
	for len(g.order) > gridScopeCap {
		delete(g.byTag, g.order[0])
		g.order = g.order[1:]
	}
}

// bareValuesRead reports whether a grid read answers its values alone, no
// dimension or member: fields=totals with totals_only (a KPI tile's poll),
// fields=cells on a grid (a grid widget's).
func bareValuesRead(r *http.Request, metaOnly, totalsOnly bool, gridDefID string) bool {
	fields := r.URL.Query().Get("fields")
	if totalsOnly {
		return fields == "totals"
	}
	return !metaOnly && gridDefID != "" && fields == "cells"
}

// memberDimsOf are ids and the dimensions their members derive from or roll
// up through, with the member properties whose changes reach ids' members:
// ids and their parent dimensions any change; a grouping's source dimension
// only changes to the property it groups by (source_property) — a cost line's
// quantity changes no activity, project or region (50 people on one model,
// 2026-12-15) — or any, for a grouping naming none.
func memberDimsOf(allDims []gridDimension, ids ...string) map[string]map[string]bool {
	byID := make(map[string]*gridDimension, len(allDims))
	for i := range allDims {
		byID[allDims[i].ID] = &allDims[i]
	}
	out := map[string]map[string]bool{}
	type step struct {
		id   string
		prop *string // the property followed, nil any
	}
	follow := func(id string, prop *string) bool {
		want, seen := out[id]
		switch {
		case seen && want == nil:
			return false // any change already
		case prop == nil:
			out[id] = nil
		case seen && want[*prop]:
			return false
		default:
			if want == nil {
				want = map[string]bool{}
			}
			want[*prop] = true
			out[id] = want
		}
		return true
	}
	queue := make([]step, 0, len(ids))
	for _, id := range ids {
		queue = append(queue, step{id: id})
	}
	for len(queue) > 0 {
		st := queue[0]
		queue = queue[1:]
		if st.id == "" || !follow(st.id, st.prop) {
			continue
		}
		if d := byID[st.id]; d != nil {
			if d.ParentDimensionID != nil {
				queue = append(queue, step{id: *d.ParentDimensionID, prop: st.prop})
			}
			if d.SourceDimensionID != nil {
				var prop *string
				if d.SourceProperty != nil && *d.SourceProperty != "" {
					prop = d.SourceProperty
				}
				queue = append(queue, step{id: *d.SourceDimensionID, prop: prop})
			}
		}
	}
	return out
}
