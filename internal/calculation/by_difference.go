package calculation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// A pass following a driver change (a cost line's quantity) recalculates a
// metric at the few cells the change reaches. Each such metric still went
// through every one of its cells — a map built for every kept cell, every
// stored total worked out again from every leaf, and every stored row
// compared with what the pass held — about 100 ms for each of a dozen
// metrics of 30,000-100,000 cells and a second for the largest (clf), on a
// pass of 1.9 s (development-programme copy, 2026-12-15). The owner's target
// is a second from a save to its figures.
//
// For a metric whose stored rows above its leaves are sums of its leaves —
// agg_rule sum, time_summary sum, its dimensions adding up or totalling as
// one member (first, last: those rows sum the leaves at that member) — a change
// that leaves every cell where it was (values change, none appear or go, no
// member is removed) is
// written by the difference: only the cells of the region are evaluated, and
// the stored rows above a changed cell — the one-dimension totals of its
// members and their parents, the aggregate periods of a one-dimension
// metric, the grand total — move by its change. Anything else (a cell
// appearing or going, a failure, another rule) takes the whole partial path.
//
// On the time-series path a metric whose time_summary is last or first is
// written so too (edgeOverTime): a stored row there that leaves time open,
// or pins an aggregate period, is the sum of its leaves at its edge period —
// the last (first) of its periods where one of them holds a value. A change
// that leaves every cell where it was leaves each row's edge where it was,
// so a changed cell moves such a row only when it lies at the row's edge.
// pm_fc_cum, CUMULATE with time_summary last, worked out each of its 32,000
// cells and every total again for a cost line's change: 80-115 ms at the end
// of the pass, a third of it (development-programme copy, 2026-12-16).

// regionCellCap bounds the cells a pass evaluates this way.
const regionCellCap = 50000

// edgeLookupCap bounds the stored cells one metric's write looks up to find
// its rows' edge periods (edgeOverTime); past it the whole path decides.
const edgeLookupCap = 200000

// edgesByDifference counts the metrics written by the difference at their
// rows' edge periods (a test sees the path taken).
var edgesByDifference atomic.Int64

// cellValue evaluates one leaf cell: its value, whether it holds one (no
// value, as a pass writes no row there), and an error other than that.
type cellValue func(combo map[string]string) (float64, bool, error)

// summedAbove reports whether def's stored rows above its leaves are sums
// of its leaves on both paths: agg_rule sum (not a formula, a rate or a
// pick-list's keys), time_summary sum on a time dimension, and each of its
// dimensions adding up, totalling as one member or not totalling (no row)
// — never an average (rollup.RuleCombo).
func summedAbove(def *MetricDef, dims []string, allDims map[string]*rollup.Dimension, dimIDToName map[string]string, axis *timeAxis) bool {
	if def == nil || def.IsInput || def.Text || def.PicklistDimID != "" || len(dims) == 0 {
		return false
	}
	if def.AggRule != string(rollup.AggSum) || EffectiveAggRule(def.AggRule, def.Formula, dimIDToName) != string(rollup.AggSum) {
		return false
	}
	if def.AggNumeratorID != "" || def.AggDenominatorID != "" {
		return false
	}
	if axis != nil && def.TimeSummary != "" && def.TimeSummary != "sum" {
		return false
	}
	plain := func(rule string) bool {
		switch rule {
		case "", "sum", "first", "last", "none":
			return true
		}
		return false
	}
	for _, d := range dims {
		dim := allDims[d]
		if dim == nil || !plain(dim.TotalRule) || !plain(dim.MetricRules[def.ID]) {
			return false
		}
	}
	return true
}

// edgeOverTime reports whether def's stored rows above its leaves are, on
// the time-series path (tsEvaluator.finish), its leaves' sums at one period:
// summedAbove but for time_summary last or first, and a time dimension that
// adds up (finish leaves time to the positions, so a total rule there would
// read otherwise).
func edgeOverTime(def *MetricDef, dims []string, allDims map[string]*rollup.Dimension, dimIDToName map[string]string, axis *timeAxis) bool {
	if def == nil || axis == nil || (def.TimeSummary != "last" && def.TimeSummary != "first") {
		return false
	}
	if t := allDims[axis.dim.ID]; t == nil || (t.TotalRule != "" && t.TotalRule != "sum") ||
		(t.MetricRules[def.ID] != "" && t.MetricRules[def.ID] != "sum") {
		return false
	}
	summed := *def
	summed.TimeSummary = "sum"
	return summedAbove(&summed, dims, allDims, dimIDToName, axis)
}

// regionCells are the leaf cells of r over dims, in each dimension's leaf
// order; false past regionCellCap.
func regionCells(r *region, dims []string, allDims map[string]*rollup.Dimension) ([]map[string]string, bool) {
	lists := make([][]string, len(dims))
	total := 1
	for i, d := range dims {
		dim := allDims[d]
		if dim == nil {
			return nil, false
		}
		leaves := rollup.LeafCodes(dim)
		if set, bounded := r.bound[d]; bounded {
			kept := make([]string, 0, len(set))
			for _, c := range leaves {
				if set[c] {
					kept = append(kept, c)
				}
			}
			leaves = kept
		}
		lists[i] = leaves
		total *= len(leaves)
		if total > regionCellCap {
			return nil, false
		}
	}
	if total == 0 {
		return nil, true
	}
	out := make([]map[string]string, 0, total)
	idx := make([]int, len(dims))
	for {
		combo := make(map[string]string, len(dims))
		for i, d := range dims {
			combo[d] = lists[i][idx[i]]
		}
		out = append(out, combo)
		i := len(dims) - 1
		for ; i >= 0; i-- {
			idx[i]++
			if idx[i] < len(lists[i]) {
				break
			}
			idx[i] = 0
		}
		if i < 0 {
			return out, true
		}
	}
}

// ancestry gives a dimension's member codes from a code up to its roots.
type ancestry map[string]map[string]string // dimension ID → code → parent code

func newAncestry(dims []string, allDims map[string]*rollup.Dimension) ancestry {
	a := make(ancestry, len(dims))
	for _, d := range dims {
		parents := map[string]string{}
		if dim := allDims[d]; dim != nil {
			for _, m := range dim.Members {
				if m.ParentCode != "" {
					parents[m.Code] = m.ParentCode
				}
			}
		}
		a[d] = parents
	}
	return a
}

// upFrom is code and its ancestors on dimension d.
func (a ancestry) upFrom(d, code string) []string {
	out := []string{code}
	seen := map[string]bool{code: true}
	for p, ok := a[d][code]; ok && !seen[p]; p, ok = a[d][p] {
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// writeByDifference writes def's recalculation over inc's region by the
// difference (see the file comment): true when it did, false when the
// metric, or what the region holds, is for the whole partial path — then
// nothing was written. eval evaluates one leaf cell. edges: the metric is
// on the time-series path, where a time_summary last or first is written
// so too (edgeOverTime).
func (s *Scheduler) writeByDifference(ctx context.Context, def *MetricDef, modelID, revisionID string, dims []string,
	allDims map[string]*rollup.Dimension, dimIDToName map[string]string, axis *timeAxis, edges bool, inc *increment, eval cellValue,
) (bool, error) {
	if !inc.partial() || inc.old == nil || inc.removals {
		return false, nil
	}
	edge := ""
	if !summedAbove(def, dims, allDims, dimIDToName, axis) {
		if !edges || !edgeOverTime(def, dims, allDims, dimIDToName, axis) {
			return false, nil
		}
		edge = def.TimeSummary
	}
	cells, ok := regionCells(inc.in, dims, allDims)
	if !ok {
		return false, nil
	}
	up := newAncestry(dims, allDims)
	leafOf := make(map[string]map[string]bool, len(dims))
	for _, d := range dims {
		set := map[string]bool{}
		for _, c := range rollup.LeafCodes(allDims[d]) {
			set[c] = true
		}
		leafOf[d] = set
	}
	// The members a stored row above the leaves totals at, per dimension it
	// does not pin or pins at a parent (ruledAt, as atChosen applies them): a
	// leaf counts in the row only there. A chosen member that is not a leaf
	// is for the whole path (its two paths read it differently).
	chosenAt := map[string]map[string]string{}
	usable := true
	counts := func(key string, row, leaf map[string]string) bool {
		ch, seen := chosenAt[key]
		if !seen {
			_, ch, _ = ruledAt(allDims, def.ID, dims, row)
			chosenAt[key] = ch
			for d, code := range ch {
				if !leafOf[d][code] {
					usable = false
				}
			}
		}
		for d, code := range ch {
			if leaf[d] != code {
				return false
			}
		}
		return true
	}
	at := newEdgeFinder(edge, dims, allDims, axis, leafOf, inc.old, chosenAt)
	type change struct {
		combo map[string]string
		key   string
		value float64
	}
	var changed []change
	moved := map[string]float64{} // a stored row above the leaves → by how much
	for _, combo := range cells {
		k := dimKey(combo)
		was, had := inc.old[k]
		v, has, err := eval(combo)
		if err != nil || had != has {
			return false, nil // a failure, or a cell appearing or going: the whole path decides
		}
		if !has || v == was {
			continue
		}
		changed = append(changed, change{combo, k, v})
		delta := v - was
		if total := dimKey(map[string]string{}); total != k {
			if _, stored := inc.old[total]; stored && counts(total, map[string]string{}, combo) && at.edge(total, map[string]string{}, combo) {
				moved[total] += delta
			}
		}
		for _, d := range dims {
			for _, code := range up.upFrom(d, combo[d]) {
				row := map[string]string{d: code}
				above := dimKey(row)
				if above == k {
					continue // a one-dimension metric's leaf is its own row
				}
				if _, stored := inc.old[above]; stored && counts(above, row, combo) && at.edge(above, row, combo) {
					moved[above] += delta
				}
			}
		}
		if !usable || at.over {
			return false, nil
		}
	}
	if len(changed) == 0 {
		inc.out = nil
		return true, nil
	}
	ins := make([]CalcResultRow, 0, len(changed)+len(moved))
	box := make(map[string]map[string]bool, len(dims))
	for _, c := range changed {
		ins = append(ins, CalcResultRow{DimMembers: c.combo, Value: c.value})
		for _, d := range dims {
			if box[d] == nil {
				box[d] = map[string]bool{}
			}
			box[d][c.combo[d]] = true
		}
	}
	for k, delta := range moved {
		if delta == 0 {
			continue
		}
		combo, err := parseDimKey(k)
		if err != nil {
			return false, nil
		}
		ins = append(ins, CalcResultRow{DimMembers: combo, Value: inc.old[k] + delta})
	}
	// Behind the pass when it writes so, with the other metrics' cells
	// (Store.WriteCellsBehind): a mismatch there undoes the pass, which runs
	// again as before.
	if s.store.writesBehind(ctx) {
		s.store.WriteCellsBehind(ctx, def.ID, ins, nil, nil, -1)
	} else if err := s.store.InTx(ctx, func(tx pgx.Tx) error {
		ok, err := s.store.ReplaceResultRowsTx(ctx, tx, modelID, revisionID, def.ID, ins)
		if err != nil {
			return fmt.Errorf("write results: %w", err)
		}
		if !ok {
			return errByDifferenceMismatch // the table held other rows than the pass read: nothing written
		}
		return nil
	}); errors.Is(err, errByDifferenceMismatch) {
		return false, nil
	} else if err != nil {
		return true, err
	}
	// What the pass holds for its readers: the values it read, moved.
	// A copy of the table's memory, not a map built key by key: clf's
	// 86,000 values took 40% of its pass that way (2026-12-16).
	next := maps.Clone(inc.old)
	for _, r := range ins {
		next[dimKey(r.DimMembers)] = r.Value
	}
	shareKeyCoords(next, inc.old) // the same keys when it grew by none
	s.rememberValues(ctx, def.ID, next)
	if edge != "" {
		edgesByDifference.Add(1)
	}
	inc.out = &region{bound: box, aggregates: len(moved) > 0}
	return true, nil
}

// errByDifferenceMismatch undoes a write by the difference whose metric held
// other rows than the pass read.
var errByDifferenceMismatch = fmt.Errorf("results differed from what the pass read")

// parseDimKey is a stored row's members from its key (dimKey).
func parseDimKey(k string) (map[string]string, error) {
	combo := map[string]string{}
	if err := json.Unmarshal([]byte(k), &combo); err != nil {
		return nil, err
	}
	return combo, nil
}

// edgeFinder tells whether a changed leaf lies at a stored row's edge
// period (edgeOverTime). Without an edge (kind "") every row sums its
// leaves, and edge reports true.
type edgeFinder struct {
	kind    string // "last", "first" or ""
	dims    []string
	allDims map[string]*rollup.Dimension
	axis    *timeAxis
	leafOf  map[string]map[string]bool
	old     map[string]float64
	chosen  map[string]map[string]string // the rows' rule-chosen members, as counts finds them
	edges   map[string]int               // row key → its edge position; -1: none
	leaves  map[[2]string][]string       // (dimension, code) → the leaf codes under code ("": all)
	looked  int
	over    bool // past edgeLookupCap: the whole path decides
}

func newEdgeFinder(kind string, dims []string, allDims map[string]*rollup.Dimension, axis *timeAxis,
	leafOf map[string]map[string]bool, old map[string]float64, chosen map[string]map[string]string,
) *edgeFinder {
	return &edgeFinder{kind: kind, dims: dims, allDims: allDims, axis: axis, leafOf: leafOf, old: old, chosen: chosen,
		edges: map[string]int{}, leaves: map[[2]string][]string{}}
}

// edge reports whether leaf, which counts in the stored row at key, moves
// it: always where the row pins a leaf period (one period: the sum there),
// else only at the row's edge period. counts has run for key.
func (f *edgeFinder) edge(key string, row, leaf map[string]string) bool {
	if f.kind == "" {
		return true
	}
	timeID := f.axis.dim.ID
	if code, ok := row[timeID]; ok && f.leafOf[timeID][code] {
		return true
	}
	pos, ok := f.axis.index[leaf[timeID]]
	if !ok {
		f.over = true
		return false
	}
	e, seen := f.edges[key]
	if !seen {
		e = f.find(key, row)
		f.edges[key] = e
	}
	return e == pos
}

// find is the row's edge period: the last (first) of its periods — the
// aggregate period's leaves, or every period — where a leaf it reduces
// holds a stored value, each other dimension at its pin, at its
// rule-chosen member, or open. Stored values are what the pass read; a
// change written this way makes no cell appear or go, so the edge is the
// one after it too.
func (f *edgeFinder) find(key string, row map[string]string) int {
	timeID := f.axis.dim.ID
	var positions []int
	if code, ok := row[timeID]; ok {
		positions = f.axis.leafPositions(code)
	} else {
		positions = make([]int, len(f.axis.periods))
		for i := range positions {
			positions[i] = i
		}
	}
	var nonTime []string
	var lists [][]string
	for _, d := range f.dims {
		if d == timeID {
			continue
		}
		code, pinned := row[d]
		if c, ok := f.chosen[key][d]; ok {
			code, pinned = c, true
		}
		if !pinned {
			code = ""
		}
		l := f.leavesUnder(d, code)
		if len(l) == 0 {
			return -1
		}
		nonTime, lists = append(nonTime, d), append(lists, l)
	}
	combo := make(map[string]string, len(f.dims))
	for i := range positions {
		pos := positions[i]
		if f.kind == "last" {
			pos = positions[len(positions)-1-i]
		}
		combo[timeID] = f.axis.periods[pos].Code
		if f.anyHeld(combo, nonTime, lists, 0) {
			return pos
		}
		if f.over {
			return -1
		}
	}
	return -1
}

// anyHeld reports whether a leaf with combo's members, and one of lists[i:]
// on nonTime[i:], holds a stored value.
func (f *edgeFinder) anyHeld(combo map[string]string, nonTime []string, lists [][]string, i int) bool {
	if i == len(nonTime) {
		if f.looked++; f.looked > edgeLookupCap {
			f.over = true
			return false
		}
		_, ok := f.old[dimKey(combo)]
		return ok
	}
	for _, c := range lists[i] {
		combo[nonTime[i]] = c
		if f.anyHeld(combo, nonTime, lists, i+1) {
			return true
		}
		if f.over {
			return false
		}
	}
	return false
}

// leavesUnder is dimension d's leaf codes under code, in leaf order; every
// leaf for "".
func (f *edgeFinder) leavesUnder(d, code string) []string {
	k := [2]string{d, code}
	if l, ok := f.leaves[k]; ok {
		return l
	}
	all := rollup.LeafCodes(f.allDims[d])
	l := all
	switch {
	case code == "":
	case f.leafOf[d][code]:
		l = []string{code}
	default:
		sub := subtreeCodes(f.allDims[d], code)
		l = nil
		for _, c := range all {
			if sub[c] {
				l = append(l, c)
			}
		}
	}
	f.leaves[k] = l
	return l
}
