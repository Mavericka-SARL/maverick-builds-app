package calculation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// increment is one metric's part in a pass that follows written cells
// (region.go): in is the region of its cells to evaluate (unbounded:
// every cell), out the region that changed (nil: nothing), old and oldText
// the values and texts it held. A nil *increment is an ordinary pass:
// every cell evaluated, the whole set replaced.
type increment struct {
	in      *region
	out     *region
	old     map[string]float64
	oldText map[string]string
	// kept are the keys of the rows the pass copied from old (CalcResultRow.kept).
	kept map[string]bool
	// removals: the pass removes members (passRequest.removed). Their cells
	// are no longer the dimension's, so a write by the difference cannot see
	// them go (writeByDifference).
	removals bool
}

// keep records that the row at key k was copied from what the metric held.
func (inc *increment) keep(k string) {
	if inc.kept == nil {
		inc.kept = map[string]bool{}
	}
	inc.kept[k] = true
}

// partial reports whether only the cells in inc.in are evaluated.
func (inc *increment) partial() bool {
	return inc != nil && inc.in != nil && !inc.in.unbounded()
}

// incremental is a pass's bookkeeping of what changed.
type incremental struct {
	on           bool
	req          passRequest
	requested    map[string]bool
	status       map[string]string // metric ID → its partition's status before the pass
	allDims      map[string]*rollup.Dimension
	metricDimIDs map[string][]string
	dimIDToName  map[string]string
	defs         map[string]*MetricDef

	// seeds are where each reader of changed member properties starts
	// (req.members): the members' cells, or everywhere.
	seeds map[string]*region

	mu      sync.Mutex
	changed map[string]*region // metric ID → what changed in this pass
	shapes  map[string]readShape
	groups  grouper        // carries a change through groupings (groupedCodes)
	props   propertyValues // a criteria range over a property (memberProperties)
	// textNow reads a text metric's values as they are now (the pass
	// cache, or the database); textBefore holds, for each text metric this
	// pass recalculated, what it held before (done) — the criteria ranges
	// rangeValues reads.
	textNow    func(def *MetricDef) (map[string]string, error)
	textBefore map[string]map[string]string
	// valueNow and valueBefore are textNow and textBefore for a pick-list
	// metric, whose cells hold member keys.
	valueNow    func(def *MetricDef) (map[string]float64, error)
	valueBefore map[string]map[string]float64
	byName      map[string]string // metric name, lower-case → ID
}

// rangeValues is a rangeValues over the pass: the members the text metric
// name names at its cells within changed's bounds, as it held them before
// the pass and as it holds them now.
func (inc *incremental) rangeValues(name string, changed *region) (map[string]bool, bool) {
	if inc.byName == nil {
		inc.byName = make(map[string]string, len(inc.defs))
		for id, d := range inc.defs {
			inc.byName[strings.ToLower(d.Name)] = id
		}
	}
	id := inc.byName[name]
	def := inc.defs[id]
	if def == nil || inc.textNow == nil {
		return nil, false
	}
	var now map[string]string
	var before map[string]string
	switch {
	case def.Text:
		var err error
		if now, err = inc.textNow(def); err != nil {
			return nil, false
		}
		before = inc.textBefore[id]
	case def.PicklistDimID != "":
		// Member keys: the codes of the pick-list dimension's members, and
		// of those this pass removed from it.
		codeOf := map[float64]string{}
		if d := inc.allDims[def.PicklistDimID]; d != nil {
			for _, m := range d.Members {
				codeOf[formula.PicklistKey(m.Code)] = m.Code
			}
		}
		for _, c := range inc.req.removed[def.PicklistDimID] {
			codeOf[formula.PicklistKey(c)] = c
		}
		decode := func(vals map[string]float64) (map[string]string, bool) {
			out := make(map[string]string, len(vals))
			for k, v := range vals {
				code, ok := codeOf[v]
				if !ok {
					return nil, false
				}
				out[k] = code
			}
			return out, true
		}
		vals, err := inc.valueNow(def)
		if err != nil {
			return nil, false
		}
		var ok bool
		if now, ok = decode(vals); !ok {
			return nil, false
		}
		if old, had := inc.valueBefore[id]; had {
			if before, ok = decode(old); !ok {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	dims := inc.metricDimIDs[id]
	out := map[string]bool{}
	var ks, vs [8]string
	collect := func(held map[string]string) bool {
		for key, text := range held {
			n, fast := KeyMembers(key, &ks, &vs)
			if !fast {
				return false
			}
			in := true
			for d, set := range changed.bound {
				if !slices.Contains(dims, d) {
					continue // a dimension the range does not have: every cell
				}
				code := ""
				for j := 0; j < n; j++ {
					if ks[j] == d {
						code = vs[j]
					}
				}
				if !set[code] {
					in = false
					break
				}
			}
			if in && text != "" {
				out[text] = true
			}
		}
		return true
	}
	if !collect(now) {
		return nil, false
	}
	if before != nil && !collect(before) {
		return nil, false
	}
	return out, true
}

// newIncremental starts the bookkeeping of a pass. A pass that knows no
// written cells, or cannot read the partitions' state, runs as an
// ordinary pass.
func (s *Scheduler) newIncremental(ctx context.Context, modelID, revisionID, timePartition string, req passRequest,
	allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string, dimIDToName map[string]string, defs map[string]*MetricDef,
) *incremental {
	inc := &incremental{req: req, allDims: allDims, metricDimIDs: metricDimIDs, dimIDToName: dimIDToName, defs: defs,
		changed: map[string]*region{}, shapes: map[string]readShape{}, requested: map[string]bool{}}
	inc.textNow = func(def *MetricDef) (map[string]string, error) { return s.textMap(ctx, def, modelID, revisionID) }
	inc.valueNow = func(def *MetricDef) (map[string]float64, error) { return s.valueMap(ctx, def, modelID, revisionID) }
	if !req.followed() {
		return inc
	}
	status, err := s.store.LoadPartitionStatuses(ctx, modelID, revisionID, timePartition)
	if err != nil {
		s.log.Warn().Err(err).Msg("load partition states: recalculating every cell")
		return inc
	}
	inc.on, inc.status = true, status
	for _, id := range req.ids {
		inc.requested[id] = true
	}
	for _, c := range req.cells {
		inc.changed[c.MetricID] = inc.changed[c.MetricID].union(cellRegion(allDims, metricDimIDs[c.MetricID], c.Combo))
	}
	inc.seeds = memberSeeds(req, allDims, metricDimIDs, dimIDToName, defs)
	inc.removalSeeds()
	return inc
}

// removalSeeds follows req.removed. An input placed on a removed member's
// dimension lost its cells there (the member's facts went with it); a
// calculated metric placed there drops its cells there, so it starts at
// them; a reader of the dimension's members (req.readers) starts there when
// it reads the dimension at its own member, else everywhere. Deleting a
// project recalculated the metrics it reached, not the whole revision and
// every reader of every dimension it touched (2026-12-11).
func (inc *incremental) removalSeeds() {
	if len(inc.req.removed) == 0 {
		return
	}
	readers := make(map[string]bool, len(inc.req.readers))
	for _, id := range inc.req.readers {
		readers[id] = true
	}
	// A reader of one removed dimension is no reader of another
	// (passRequest.removedReaders); a request that names none counts every
	// reader for each.
	readerOf := func(dimID, id string) bool {
		if inc.req.removedReaders == nil {
			return readers[id]
		}
		return slices.Contains(inc.req.removedReaders[dimID], id)
	}
	if inc.seeds == nil {
		inc.seeds = map[string]*region{}
	}
	for id, def := range inc.defs {
		dims := inc.metricDimIDs[id]
		var seed *region
		for dimID, codes := range inc.req.removed {
			own := slices.Contains(dims, dimID)
			if !own && !readerOf(dimID, id) {
				continue
			}
			gone := &region{bound: map[string]map[string]bool{dimID: setOf(codes)}}
			if def.IsInput {
				seed = seed.union(gone)
				continue
			}
			shape, ok := inc.shapes[id]
			if !ok {
				shape = shapeOf(def, dims, inc.allDims, inc.dimIDToName)
				inc.shapes[id] = shape
			}
			if !own || shape.everywhere || shape.moving[dimID] {
				seed = everywhere()
				continue
			}
			seed = seed.union(gone)
		}
		if seed == nil {
			continue
		}
		if def.IsInput {
			inc.changed[id] = inc.changed[id].union(seed)
		} else {
			inc.seeds[id] = inc.seeds[id].union(seed)
		}
	}
}

func setOf(codes []string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, c := range codes {
		set[c] = true
	}
	return set
}

// memberSeeds is where each reader of req.members starts: the members'
// cells when it reads the dimension at its own member — the dimension is
// one of its own, it reads no other member of it (no LOOKUP, PARENT or
// criteria range across it) and the members are leaves of it — else every
// cell. A cost line's quantity changed: its phased amounts are evaluated at
// that cost line only, not at all 575 (2026-11-27).
func memberSeeds(req passRequest, allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string,
	dimIDToName map[string]string, defs map[string]*MetricDef,
) map[string]*region {
	if len(req.members) == 0 {
		return nil
	}
	seeds := make(map[string]*region, len(req.readers))
	for _, id := range req.readers {
		def := defs[id]
		if def == nil || def.IsInput {
			continue
		}
		dims := metricDimIDs[id]
		shape := shapeOf(def, dims, allDims, dimIDToName)
		seed := &region{bound: map[string]map[string]bool{}}
		for dimID, codes := range req.members {
			own := false
			for _, d := range dims {
				if d == dimID {
					own = true
				}
			}
			leaves := map[string]bool{}
			if d := allDims[dimID]; d != nil {
				for _, c := range rollup.LeafCodes(d) {
					leaves[c] = true
				}
			}
			allLeaves := len(codes) > 0
			for _, c := range codes {
				if !leaves[c] {
					allLeaves = false
				}
			}
			if !own || shape.everywhere || shape.moving[dimID] || !allLeaves {
				seed = everywhere()
				break
			}
			set := seed.bound[dimID]
			if set == nil {
				set = map[string]bool{}
				seed.bound[dimID] = set
			}
			for _, c := range codes {
				set[c] = true
			}
		}
		seeds[id] = seed
	}
	return seeds
}

// plan decides whether comp runs and, in a pass following cells, each
// member's increment. A component runs whole when it is forced (asked for
// without cells), was not calculated cleanly before (never, or failing), or
// is a recurrence, a text or a time-series calculation (evaluated whole,
// written as a difference). It does not run when nothing it reads changed:
// a prerequisite Plan pulled in, or a metric the written cells reach only
// through values that came out the same.
func (inc *incremental) plan(comp metricformula.Component) (map[string]*increment, bool) {
	if !inc.on {
		return nil, true
	}
	inPass, forced := false, false
	members := map[string]bool{}
	for _, id := range comp.Members {
		members[id] = true
		d := inc.defs[id]
		if d == nil || d.IsInput {
			continue
		}
		if inc.requested[id] {
			inPass = true
		}
		if (inc.requested[id] && inc.req.forcedID(id)) || inc.status[id] != "clean" {
			forced = true
		}
	}
	if !inPass && !forced {
		return nil, false
	}
	var in *region
	if forced {
		in = everywhere()
	} else {
		inc.mu.Lock()
		for _, id := range comp.Members {
			def := inc.defs[id]
			if def == nil || def.IsInput {
				continue
			}
			shape, ok := inc.shapes[id]
			if !ok {
				shape = shapeOf(def, inc.metricDimIDs[id], inc.allDims, inc.dimIDToName)
				inc.shapes[id] = shape
			}
			for _, depID := range dependencyIDs(def) {
				if members[depID] {
					continue
				}
				dep := inc.defs[depID]
				if dep == nil {
					continue
				}
				changed := inc.changed[depID]
				if changed == nil {
					continue
				}
				rule := EffectiveAggRule(dep.AggRule, dep.Formula, inc.dimIDToName)
				readerRule := EffectiveAggRule(def.AggRule, def.Formula, inc.dimIDToName)
				if inc.groups == nil {
					inc.groups = groupedCodes(inc.allDims, inc.req.removedHeld)
				}
				if inc.props == nil {
					inc.props = memberProperties(inc.allDims, inc.req.removedHeld)
				}
				pr := project(changed, dep, inc.metricDimIDs[depID], rule, shape, inc.metricDimIDs[id], readerRule, inc.groups, inc.rangeValues, inc.props)
				in = in.union(pr)
			}
		}
		// A reader of changed member properties starts at its seed.
		for _, id := range comp.Members {
			if seed := inc.seeds[id]; seed != nil {
				in = in.union(seed)
			}
		}
		inc.mu.Unlock()
		if in == nil {
			return nil, false
		}
		if comp.Recurrence {
			in = everywhere()
		}
	}
	incs := make(map[string]*increment, len(comp.Members))
	for _, id := range comp.Members {
		incs[id] = &increment{in: in, removals: len(inc.req.removed) > 0}
	}
	return incs, true
}

// planned is the pass's plan run dry: per metric, the cells it may write —
// for a component the pass finished (finished), what it changed; for the
// others what plan gives it, its dependencies taken to change wherever they
// are evaluated — and the written inputs' cells. A metric not yet run whose
// plan is every cell is unknown instead: a guess (a reader of a member
// property across members, a criteria range it could not follow) that its
// run usually narrows. A pass not following cells plans nothing (nil). A pass not following cells writes every metric it reaches whole
// (nil: every metric of components whole). Criteria ranges are read as the
// metrics hold them now: a member moving between groups in this pass may be
// left out, which only leaves a read not marked recalculating.
func (inc *incremental) planned(components []metricformula.Component, finished map[string]bool) (map[string]*region, map[string]bool) {
	out := map[string]*region{}
	unknown := map[string]bool{}
	if !inc.on {
		return nil, nil
	}
	dry := &incremental{on: true, req: inc.req, requested: inc.requested, status: inc.status, allDims: inc.allDims,
		metricDimIDs: inc.metricDimIDs, dimIDToName: inc.dimIDToName, defs: inc.defs, seeds: inc.seeds,
		changed: map[string]*region{}, shapes: map[string]readShape{},
		textNow: inc.textNow, valueNow: inc.valueNow}
	inc.mu.Lock()
	for id, r := range inc.changed {
		dry.changed[id] = r
		if r != nil {
			out[id] = r
		}
	}
	inc.mu.Unlock()
	for _, comp := range components {
		// A component the pass finished changed what it recorded (done):
		// its own result, not a projection.
		if finished[comp.Members[0]] {
			continue
		}
		incs, run := dry.plan(comp)
		if !run {
			continue
		}
		for _, id := range comp.Members {
			r := everywhere()
			if i := incs[id]; i != nil && i.in != nil {
				r = i.in
			}
			dry.changed[id] = r
			if r.unbounded() {
				unknown[id] = true // a guess until it runs
				continue
			}
			out[id] = r
		}
	}
	return out, unknown
}

// done records what comp's members changed.
func (inc *incremental) done(comp metricformula.Component, incs map[string]*increment) {
	if !inc.on {
		return
	}
	inc.mu.Lock()
	defer inc.mu.Unlock()
	for _, id := range comp.Members {
		if i := incs[id]; i != nil {
			inc.changed[id] = i.out
			if d := inc.defs[id]; d != nil && d.Text && i.oldText != nil {
				if inc.textBefore == nil {
					inc.textBefore = map[string]map[string]string{}
				}
				inc.textBefore[id] = i.oldText
			} else if d != nil && d.PicklistDimID != "" && i.old != nil {
				if inc.valueBefore == nil {
					inc.valueBefore = map[string]map[string]float64{}
				}
				inc.valueBefore[id] = i.old
			}
		}
	}
}

// dependencyIDs are the metrics def reads: its formula's references and a
// ratio's numerator and denominator.
func dependencyIDs(def *MetricDef) []string {
	ids := append([]string{}, def.DependsOnID...)
	if def.AggNumeratorID != "" {
		ids = append(ids, def.AggNumeratorID)
	}
	if def.AggDenominatorID != "" {
		ids = append(ids, def.AggDenominatorID)
	}
	return ids
}

// loadHeld reads the values and texts def holds before inc's pass writes it.
func (s *Scheduler) loadHeld(ctx context.Context, def *MetricDef, modelID, revisionID string, inc *increment) error {
	old, err := s.valueMap(ctx, def, modelID, revisionID)
	if err != nil {
		return fmt.Errorf("load the values %s holds: %w", def.Name, err)
	}
	inc.old, inc.oldText = old, map[string]string{}
	if def.Text {
		if inc.oldText, err = s.textMap(ctx, def, modelID, revisionID); err != nil {
			return fmt.Errorf("load the texts %s holds: %w", def.Name, err)
		}
	}
	return nil
}

// cleared records in inc that def's results were all deleted.
func (inc *increment) cleared(dimIDs []string, allDims map[string]*rollup.Dimension) {
	if inc != nil && inc.old != nil {
		inc.out = diffResults(nil, inc.old, inc.oldText, dimIDs, allDims, nil).changed
	}
}

// persistRows replaces def's result set with rows in a transaction of its
// own: in an ordinary pass the whole set (ReplaceResultsTx), in a pass
// following cells only the difference from what it held, which inc
// records. A difference of nothing writes nothing.
func (s *Scheduler) persistRows(ctx context.Context, def *MetricDef, modelID, revisionID string, rows []CalcResultRow,
	inc *increment, dimIDs []string, allDims map[string]*rollup.Dimension,
) error {
	if inc == nil || inc.old == nil {
		return s.store.WriteBehind(ctx, func(tx pgx.Tx) error {
			if err := s.store.ReplaceResultsTx(ctx, tx, modelID, revisionID, def.ID, rows); err != nil {
				return fmt.Errorf("write results: %w", err)
			}
			return nil
		})
	}
	diff := diffResults(rows, inc.old, inc.oldText, dimIDs, allDims, inc.kept)
	if len(diff.del) == 0 && len(diff.ins) == 0 {
		inc.out = nil
		return nil
	}
	if s.store.writesBehind(ctx) {
		// Behind the pass: what changed is known now; a table holding other
		// rows than the pass read undoes the pass, which runs again as
		// before (writeDiffTx then replaces the set whole).
		inc.out = diff.changed
		s.store.WriteCellsBehind(ctx, def.ID, nil, diff.del, diff.ins, len(rows))
		return nil
	}
	return s.store.InTx(ctx, func(tx pgx.Tx) error {
		return s.writeDiffTx(ctx, tx, def, modelID, revisionID, rows, diff, inc)
	})
}

// writeRowsTx is persistRows inside tx (a recurrence writes its members in
// one transaction).
func (s *Scheduler) writeRowsTx(ctx context.Context, tx pgx.Tx, def *MetricDef, modelID, revisionID string, rows []CalcResultRow,
	inc *increment, dimIDs []string, allDims map[string]*rollup.Dimension,
) error {
	if inc == nil || inc.old == nil {
		if err := s.store.ReplaceResultsTx(ctx, tx, modelID, revisionID, def.ID, rows); err != nil {
			return fmt.Errorf("write results: %w", err)
		}
		return nil
	}
	diff := diffResults(rows, inc.old, inc.oldText, dimIDs, allDims, inc.kept)
	if len(diff.del) == 0 && len(diff.ins) == 0 {
		inc.out = nil
		return nil
	}
	return s.writeDiffTx(ctx, tx, def, modelID, revisionID, rows, diff, inc)
}

// writeDiffTx writes diff. When the metric then holds another number of
// rows than rows — the table held what the pass did not read: a
// duplicate, a row written meanwhile — the whole set is replaced instead,
// and its change is unbounded.
func (s *Scheduler) writeDiffTx(ctx context.Context, tx pgx.Tx, def *MetricDef, modelID, revisionID string, rows []CalcResultRow, diff resultDiff, inc *increment) error {
	inc.out = diff.changed
	ok, err := s.store.ApplyResultsDiffTx(ctx, tx, modelID, revisionID, def.ID, diff.del, diff.ins, len(rows))
	if err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	if !ok {
		s.log.Warn().Str("metric", def.Name).Msg("results differed from what the pass read: replacing them whole")
		inc.out = everywhere()
		if err := s.store.ReplaceResultsTx(ctx, tx, modelID, revisionID, def.ID, rows); err != nil {
			return fmt.Errorf("write results: %w", err)
		}
	}
	return nil
}

// prefetchHeld reads, in dependency order on a goroutine of its own, the
// values each metric of a pass following cells holds, so a metric finds
// them in the pass cache instead of reading them when its turn comes: the
// education model's largest metric spent 60 ms of its turn reading its
// 19,500 rows (2026-10-20). A metric that writes first keeps what it wrote
// (valueMap never replaces a cached set). The returned func stops it and
// waits for it.
func (s *Scheduler) prefetchHeld(ctx context.Context, components []metricformula.Component, inc *incremental, modelID, revisionID string) func() {
	if !inc.on || s.store.pool == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, comp := range components {
			for _, id := range comp.Members {
				if ctx.Err() != nil {
					return
				}
				def := inc.defs[id]
				if def == nil || def.IsInput || !inc.requested[id] {
					continue
				}
				// A metric of very many cells is evaluated whole and not
				// kept (lean.go): nothing to prefetch.
				if rollup.LeafComboCount(inc.allDims, inc.metricDimIDs[id]) >= leanCellsAt {
					continue
				}
				_, _ = s.valueMap(ctx, def, modelID, revisionID)
				if def.Text {
					_, _ = s.textMap(ctx, def, modelID, revisionID)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
