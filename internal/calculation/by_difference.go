package calculation

import (
	"context"
	"encoding/json"
	"fmt"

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

// regionCellCap bounds the cells a pass evaluates this way.
const regionCellCap = 50000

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
// nothing was written. eval evaluates one leaf cell.
func (s *Scheduler) writeByDifference(ctx context.Context, def *MetricDef, modelID, revisionID string, dims []string,
	allDims map[string]*rollup.Dimension, dimIDToName map[string]string, axis *timeAxis, inc *increment, eval cellValue,
) (bool, error) {
	if !inc.partial() || inc.old == nil || inc.removals || !summedAbove(def, dims, allDims, dimIDToName, axis) {
		return false, nil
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
			if _, stored := inc.old[total]; stored && counts(total, map[string]string{}, combo) {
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
				if _, stored := inc.old[above]; stored && counts(above, row, combo) {
					moved[above] += delta
				}
			}
		}
		if !usable {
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
	wrote := false
	if err := s.store.InTx(ctx, func(tx pgx.Tx) error {
		ok, err := s.store.ReplaceResultRowsTx(ctx, tx, modelID, revisionID, def.ID, ins)
		if err != nil {
			return fmt.Errorf("write results: %w", err)
		}
		if !ok {
			return errByDifferenceMismatch // the table held other rows than the pass read: undone
		}
		wrote = true
		return nil
	}); err != nil && err != errByDifferenceMismatch {
		return true, err
	}
	if !wrote {
		return false, nil
	}
	// What the pass holds for its readers: the values it read, moved.
	next := make(map[string]float64, len(inc.old))
	for k, v := range inc.old {
		next[k] = v
	}
	for _, r := range ins {
		next[dimKey(r.DimMembers)] = r.Value
	}
	s.rememberValues(ctx, def.ID, next)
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
