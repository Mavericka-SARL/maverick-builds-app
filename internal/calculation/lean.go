package calculation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// A metric with very many cells is calculated on a lean path. The ordinary
// path holds every leaf as a map of its members — about 500 bytes a cell,
// 2.4 GB for a tester's two metrics of 2.5 million cells — and writes the
// set as one statement. Here a leaf is its member indices and its value
// (20 bytes over three dimensions), each cell's members are built only to
// evaluate and to write it, the rows stream into COPY, and the pass cache
// does not keep the set (a metric reading it loads it). The totals and
// slices are reduced from the same leaves in the same order (leafRows), so
// the numbers are the ordinary path's.

// leanCellsAt is the number of cells from which a metric takes the lean
// path, its values are not kept in the pass cache, and a component holding
// or reading it runs alone (largeComponent).
var leanCellsAt int64 = 200_000

// largeComponent reports the components of a pass that hold a metric of
// leanCellsAt cells or more, or read one: their values are loaded whole
// for the evaluation, so they run one at a time (runComponents).
func largeComponent(defs map[string]*MetricDef, allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string) func(metricformula.Component) bool {
	large := func(id string) bool {
		return id != "" && len(metricDimIDs[id]) > 0 && rollup.LeafComboCount(allDims, metricDimIDs[id]) >= leanCellsAt
	}
	return func(comp metricformula.Component) bool {
		for _, id := range comp.Members {
			def := defs[id]
			if def == nil || def.IsInput {
				continue
			}
			if large(id) || large(def.AggNumeratorID) || large(def.AggDenominatorID) {
				return true
			}
			for _, dep := range def.DependsOnID {
				if large(dep) {
					return true
				}
			}
		}
		return false
	}
}

// compactRows is a metric's leaves as member indices and values, in the
// order rollup.LeafCombos enumerates them: leafRows to the reductions,
// resultSource to the write.
type compactRows struct {
	dimIDs []string
	pos    map[string]int
	codes  [][]string // per dimension, its leaf codes
	idx    []uint32   // len(dimIDs) per leaf
	vals   []float64
}

func newCompactRows(allDims map[string]*rollup.Dimension, dimIDs []string) *compactRows {
	c := &compactRows{dimIDs: dimIDs, pos: make(map[string]int, len(dimIDs)), codes: make([][]string, len(dimIDs))}
	for p, id := range dimIDs {
		c.pos[id] = p
		c.codes[p] = rollup.LeafCodes(allDims[id])
	}
	return c
}

// each calls fn with every cell, first dimension outermost and last
// fastest (LeafCombos's order): its members, fresh for each cell, and its
// member indices, valid only during the call.
func (c *compactRows) each(fn func(combo map[string]string, at []int)) {
	nd := len(c.dimIDs)
	for _, codes := range c.codes {
		if len(codes) == 0 {
			return
		}
	}
	at := make([]int, nd)
	for {
		combo := make(map[string]string, nd)
		for p, id := range c.dimIDs {
			combo[id] = c.codes[p][at[p]]
		}
		fn(combo, at)
		p := nd - 1
		for ; p >= 0; p-- {
			if at[p]++; at[p] < len(c.codes[p]) {
				break
			}
			at[p] = 0
		}
		if p < 0 {
			return
		}
	}
}

func (c *compactRows) add(at []int, v float64) {
	for _, i := range at {
		c.idx = append(c.idx, uint32(i))
	}
	c.vals = append(c.vals, v)
}

func (c *compactRows) Len() int            { return len(c.vals) }
func (c *compactRows) Value(i int) float64 { return c.vals[i] }

func (c *compactRows) Member(i int, dimID string) (string, bool) {
	p, ok := c.pos[dimID]
	if !ok {
		return "", false
	}
	return c.codes[p][c.idx[i*len(c.dimIDs)+p]], true
}

func (c *compactRows) Row(i int) (map[string]string, float64, *string) {
	nd := len(c.dimIDs)
	dims := make(map[string]string, nd)
	for p, id := range c.dimIDs {
		dims[id] = c.codes[p][c.idx[i*nd+p]]
	}
	return dims, c.vals[i], nil
}

// executeLean is executePartition's evaluation, reduction and write for a
// metric of leanCellsAt cells or more, evaluated whole (no increment).
func (s *Scheduler) executeLean(ctx context.Context, def *MetricDef, modelID, revisionID string,
	allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string, dimIDToName map[string]string, allDefs map[string]*MetricDef,
	axis *timeAxis, evalOne, aggEval cellEval,
) error {
	dimIDs := metricDimIDs[def.ID]
	rule := EffectiveAggRule(def.AggRule, def.Formula, dimIDToName)
	cells := rollup.LeafComboCount(allDims, dimIDs)

	leaves := newCompactRows(allDims, dimIDs)
	var failures, skipped, memberNA int
	var firstErr error
	leaves.each(func(combo map[string]string, at []int) {
		v, noData, err := evalOne(combo)
		if err != nil {
			// As executePartition: a failure where every value read is zero
			// is no data here; any other is the formula's.
			if noData {
				skipped++
				return
			}
			failures++
			if formula.IsMemberNotAvailable(err) {
				memberNA++
			}
			if firstErr == nil {
				firstErr = err
			}
			s.log.Debug().Err(err).Str("metric", def.Name).Msg("per-combo eval failed") // the pass logs one summary
			return
		}
		leaves.add(at, v)
	})

	// Rollup rows of the rules the client cannot combine, as
	// executePartition writes them (none past the cap — a metric this
	// large is past it).
	var extra []CalcResultRow
	if rule == string(rollup.AggFormula) || rule == string(rollup.AggRate) {
		const rollupComboCap = 20000
		for _, combo := range rollup.RollupCombos(allDims, dimIDs, rollupComboCap) {
			// At the member a total rule chooses; none: no row (migration 174).
			at, _, ok := ruledAt(allDims, def.ID, dimIDs, combo)
			if !ok {
				continue
			}
			if v, _, err := aggEval(at); err == nil {
				extra = append(extra, CalcResultRow{DimMembers: combo, Value: v})
			}
		}
	}

	if leaves.Len() == 0 && len(extra) == 0 {
		if failures == 0 || memberNA == failures {
			if err := s.store.ClearAllResults(ctx, modelID, revisionID, def.ID); err != nil {
				return fmt.Errorf("clear stale results: %w", err)
			}
			s.remember(ctx, def.ID, nil)
			if failures == 0 {
				return nil
			}
		}
		return fmt.Errorf("%d/%d combos failed to evaluate for metric %s (first error: %w)", failures, cells, def.Name, firstErr)
	}

	tail, err := s.leanTail(ctx, def, modelID, revisionID, allDims, metricDimIDs, dimIDToName, allDefs, axis, rule, leaves, extra, evalOne, aggEval)
	if err != nil {
		return err
	}
	if err := s.store.InTx(ctx, func(tx pgx.Tx) error {
		return s.store.ReplaceResultSourceTx(ctx, tx, modelID, revisionID, def.ID, sources{leaves, rowsSource(tail)})
	}); err != nil {
		s.forget(ctx, def.ID)
		return fmt.Errorf("write results: %w", err)
	}
	// Not kept for the pass: a metric reading it loads it from the
	// database, once.
	s.forget(ctx, def.ID)

	if failures > 0 {
		return fmt.Errorf("%d/%d combos failed to evaluate for metric %s (first error: %w)", failures, cells-int64(skipped), def.Name, firstErr)
	}
	return nil
}

// leanTail is every row of a lean metric above its leaves — extra (the
// rollup rows of a formula or rate rule), the one-dimension slices, the
// aggregate periods and the total — reduced from leaves as executeLean
// reduces them (the ordinary path's numbers).
func (s *Scheduler) leanTail(ctx context.Context, def *MetricDef, modelID, revisionID string,
	allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string, dimIDToName map[string]string, allDefs map[string]*MetricDef,
	axis *timeAxis, rule string, leaves *compactRows, extra []CalcResultRow, evalOne, aggEval cellEval,
) ([]CalcResultRow, error) {
	dimIDs := metricDimIDs[def.ID]
	vals := make([]float64, 0, leaves.Len()+len(extra))
	vals = append(vals, leaves.vals...)
	for _, r := range extra {
		vals = append(vals, r.Value)
	}
	aggregate := rollup.CombineAgg(vals, rollup.AggRule(rule))
	writeAggregate := true
	if axis != nil && rule != string(rollup.AggFormula) && rule != string(rollup.AggRate) {
		aggregate, writeAggregate = summarizeOverTime(leaves, axis, rule, def.TimeSummary, nil)
	}
	// The total rules, as executePartition applies them (migration 174).
	totalAt, totalChosen, totalOK := ruledAt(allDims, def.ID, dimIDs, map[string]string{})
	if !totalOK {
		writeAggregate = false
	} else if len(totalChosen) > 0 && rule != string(rollup.AggFormula) && rule != string(rollup.AggRate) {
		aggregate, writeAggregate = ruledTotal(leaves, totalChosen, axis, rule, def.TimeSummary)
	}
	if rule == string(rollup.AggFormula) && totalOK {
		total, _, totalErr := evalOne(totalAt)
		switch {
		case errors.Is(totalErr, errBlankResult):
			writeAggregate = false
		case totalErr != nil:
			return nil, fmt.Errorf("total-level evaluation failed for metric %s (agg_rule=formula): %w", def.Name, totalErr)
		default:
			aggregate = total
		}
	}
	if def.AggRule == string(rollup.AggRate) && totalOK {
		total, rateErr := s.rateTotal(ctx, def, modelID, revisionID, allDims, metricDimIDs, allDefs)
		if rateErr != nil {
			return nil, fmt.Errorf("ratio total failed for metric %s (agg_rule=rate): %w", def.Name, rateErr)
		}
		aggregate = total
	}
	if !rollup.Aggregates(rollup.AggRule(def.AggRule)) && !rollup.LeafCombo(allDims, dimIDs, totalAt) {
		writeAggregate = false
	}

	tail := append([]CalcResultRow{}, extra...)
	dimConditional := FormulaReferencesDims(def.Formula, dimIDToName)
	tail = append(tail, oneDimSliceRows(def.ID, rule, dimConditional, dimIDs, allDims, leaves, aggEval, axis, def.TimeSummary)...)
	tail = append(tail, aggregatePeriodRows(rule, dimIDs, leaves, axis, def.TimeSummary)...)
	if writeAggregate {
		tail = append(tail, CalcResultRow{DimMembers: map[string]string{}, Value: aggregate})
	}
	return tail, nil
}

// executeLeanPartial is executeLean in a pass following changed cells
// (inc.partial): only the cells inc.in holds are evaluated; every other leaf
// keeps the value it holds, read into the compact rows (loadLeanHeld), not a
// map per cell, and added in the same order a whole evaluation adds them, so
// the totals and slices leanTail reduces from them come out the same to the
// bit; and only what differs is written, inc.out naming it, so the metrics
// reading this one follow the change instead of recalculating whole. A
// project's delete evaluated all 237,300 phased cost-line cells again: 5.2 s
// of its 12.7 s pass (O002, 2026-12-14). A cell held twice, or a set the
// difference cannot be applied to, is calculated whole as before.
func (s *Scheduler) executeLeanPartial(ctx context.Context, def *MetricDef, modelID, revisionID string,
	allDims map[string]*rollup.Dimension, metricDimIDs map[string][]string, dimIDToName map[string]string, allDefs map[string]*MetricDef,
	axis *timeAxis, evalOne, aggEval cellEval, inc *increment,
) error {
	dimIDs := metricDimIDs[def.ID]
	rule := EffectiveAggRule(def.AggRule, def.Formula, dimIDToName)
	leaves := newCompactRows(allDims, dimIDs)
	held, other, ok, err := s.loadLeanHeld(ctx, modelID, revisionID, def.ID, leaves)
	if err != nil {
		return fmt.Errorf("load the values %s holds: %w", def.Name, err)
	}
	if !ok {
		inc.out = everywhere()
		return s.executeLean(ctx, def, modelID, revisionID, allDims, metricDimIDs, dimIDToName, allDefs, axis, evalOne, aggEval)
	}
	strides := leaves.strides()
	// old: what the rows written below held — every row above the leaves,
	// or of a member gone (other), and the region's leaves.
	old := make(map[string]float64, len(other))
	for k, v := range other {
		old[k] = v
	}
	var fresh []CalcResultRow
	var failures, skipped, memberNA, evaluated int
	var firstErr error
	leaves.each(func(combo map[string]string, at []int) {
		flat := flatIndex(at, strides)
		v, had := held[flat]
		if !inc.in.contains(combo) {
			if had {
				leaves.add(at, v)
			}
			return
		}
		if had {
			old[dimKey(combo)] = v
		}
		evaluated++
		v, noData, err := evalOne(combo)
		if err != nil {
			if noData {
				skipped++
				return
			}
			failures++
			if formula.IsMemberNotAvailable(err) {
				memberNA++
			}
			if firstErr == nil {
				firstErr = err
			}
			s.log.Debug().Err(err).Str("metric", def.Name).Msg("per-combo eval failed") // the pass logs one summary
			return
		}
		leaves.add(at, v)
		fresh = append(fresh, CalcResultRow{DimMembers: combo, Value: v})
	})

	// The rollup rows of a formula or rate rule: those the change reaches
	// evaluated, the others kept as held (executePartition's coverTest).
	var extra []CalcResultRow
	if rule == string(rollup.AggFormula) || rule == string(rollup.AggRate) {
		const rollupComboCap = 20000
		covers := coverTest(inc, allDims)
		for _, combo := range rollup.RollupCombos(allDims, dimIDs, rollupComboCap) {
			if !covers(combo) {
				if v, ok := other[dimKey(combo)]; ok {
					extra = append(extra, CalcResultRow{DimMembers: combo, Value: v})
				}
				continue
			}
			at, _, ok := ruledAt(allDims, def.ID, dimIDs, combo)
			if !ok {
				continue
			}
			if v, _, err := aggEval(at); err == nil {
				extra = append(extra, CalcResultRow{DimMembers: combo, Value: v})
			}
		}
	}
	if leaves.Len() == 0 && len(extra) == 0 {
		// Nothing left at all: as a whole evaluation finds it.
		inc.out = everywhere()
		return s.executeLean(ctx, def, modelID, revisionID, allDims, metricDimIDs, dimIDToName, allDefs, axis, evalOne, aggEval)
	}
	tail, err := s.leanTail(ctx, def, modelID, revisionID, allDims, metricDimIDs, dimIDToName, allDefs, axis, rule, leaves, extra, evalOne, aggEval)
	if err != nil {
		return err
	}
	rows := append(fresh, tail...)
	diff := diffResults(rows, old, nil, dimIDs, allDims, nil)
	s.forget(ctx, def.ID)
	if len(diff.del) == 0 && len(diff.ins) == 0 {
		inc.out = nil
	} else if err := s.store.InTx(ctx, func(tx pgx.Tx) error {
		inc.out = diff.changed
		applied, err := s.store.ApplyResultsDiffTx(ctx, tx, modelID, revisionID, def.ID, diff.del, diff.ins, leaves.Len()+len(tail))
		if err != nil {
			return err
		}
		if !applied {
			s.log.Warn().Str("metric", def.Name).Msg("results differed from what the pass read: replacing them whole")
			inc.out = everywhere()
			return s.store.ReplaceResultSourceTx(ctx, tx, modelID, revisionID, def.ID, sources{leaves, rowsSource(tail)})
		}
		return nil
	}); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	if failures > 0 {
		return fmt.Errorf("%d/%d combos failed to evaluate for metric %s (first error: %w)", failures, evaluated-skipped, def.Name, firstErr)
	}
	return nil
}

// strides are the place values of a leaf's member indices in flatIndex:
// the last dimension fastest, as each enumerates them.
func (c *compactRows) strides() []int64 {
	out := make([]int64, len(c.codes))
	n := int64(1)
	for p := len(c.codes) - 1; p >= 0; p-- {
		out[p] = n
		n *= int64(len(c.codes[p]))
	}
	return out
}

func flatIndex(at []int, strides []int64) int64 {
	var i int64
	for p, a := range at {
		i += int64(a) * strides[p]
	}
	return i
}

// loadLeanHeld reads what metricID holds: each leaf of c's dimensions by
// its flat index (held), every other row — above the leaves, or naming a
// member no longer there — by its key (other). ok false when a cell is held
// twice (see scanFirstDimValueMap): the caller calculates the metric whole.
func (s *Scheduler) loadLeanHeld(ctx context.Context, modelID, revisionID, metricID string, c *compactRows) (held map[int64]float64, other map[string]float64, ok bool, err error) {
	rows, err := s.store.db.Query(ctx, `
		SELECT dim_members::text, value FROM runtime.calc_result
		WHERE model_id=$1::uuid AND revision_id=$2::uuid AND metric_id=$3::uuid`, modelID, revisionID, metricID)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	nd := len(c.dimIDs)
	index := make([]map[string]int, nd)
	for p, codes := range c.codes {
		index[p] = make(map[string]int, len(codes))
		for i, code := range codes {
			index[p][code] = i
		}
	}
	strides := c.strides()
	held, other = map[int64]float64{}, map[string]float64{}
	var ks, vs [8]string
	at := make([]int, nd)
	for rows.Next() {
		var raw string
		var v float64
		if err := rows.Scan(&raw, &v); err != nil {
			return nil, nil, false, err
		}
		n, fast := KeyMembers(raw, &ks, &vs)
		var keys, codes []string
		if fast {
			keys, codes = ks[:n], vs[:n]
		} else {
			// More members than KeyMembers reads in place: decoded.
			var dm map[string]string
			if json.Unmarshal([]byte(raw), &dm) != nil {
				continue
			}
			for k, code := range dm {
				keys, codes = append(keys, k), append(codes, code)
			}
		}
		leaf := len(keys) == nd
		for j := 0; j < len(keys) && leaf; j++ {
			p, known := c.pos[keys[j]]
			if !known {
				leaf = false
				break
			}
			i, isLeaf := index[p][codes[j]]
			if !isLeaf {
				leaf = false
				break
			}
			at[p] = i
		}
		if leaf {
			f := flatIndex(at, strides)
			if _, dup := held[f]; dup {
				return nil, nil, false, nil
			}
			held[f] = v
			continue
		}
		k, valid := keyOf(raw)
		if !valid {
			continue
		}
		if _, dup := other[k]; dup {
			return nil, nil, false, nil
		}
		other[k] = v
	}
	return held, other, true, rows.Err()
}
