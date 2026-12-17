package calculation

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// A cell write changes a few cells, and a pass used to recalculate every
// cell of every metric they reach: a driver typed for one scenario of the
// education FP&A model recalculated all three scenarios of 73 metrics,
// two thirds of them to the values they already had (2026-10-20). A pass
// that knows which cells were written follows them instead:
//
//   - a written input's region is the members its cells pin;
//   - a metric's cells to evaluate are its dependencies' changed regions
//     carried onto its own dimensions (project), and only those are
//     evaluated, the others keep the values they hold;
//   - what a metric then writes is the difference from what it held, and
//     the cells that differ are the region its dependents follow.
//
// A region only ever over-states what changed: a formula that reads
// across a dimension (LOOKUP, the criteria functions, a time offset, a
// pinned reference) leaves that dimension unbounded, and whatever cannot
// be followed (an unparsed formula, a criteria range) is everywhere.

// region is the part of a metric that may have changed: per dimension ID,
// the leaf member codes; a dimension it does not bound is every member. A
// nil *region is "nothing changed".
type region struct {
	bound map[string]map[string]bool
	// aggregates: a row above the leaves changed. For a formula or rate
	// metric those rows are not their leaves combined, so a reader that
	// evaluates its own totals from them evaluates every total again.
	aggregates bool
}

func everywhere() *region { return &region{} }

// unbounded reports whether r bounds no dimension: anything may have changed.
func (r *region) unbounded() bool { return r != nil && len(r.bound) == 0 }

// union is every cell in r or o.
func (r *region) union(o *region) *region {
	if r == nil {
		return o
	}
	if o == nil {
		return r
	}
	out := &region{bound: map[string]map[string]bool{}, aggregates: r.aggregates || o.aggregates}
	for d, a := range r.bound {
		b, ok := o.bound[d]
		if !ok {
			continue // unbounded in o: unbounded in the union
		}
		u := make(map[string]bool, len(a)+len(b))
		for c := range a {
			u[c] = true
		}
		for c := range b {
			u[c] = true
		}
		out.bound[d] = u
	}
	return out
}

// contains reports whether the leaf combo lies in r.
func (r *region) contains(combo map[string]string) bool {
	for d, codes := range r.bound {
		if !codes[combo[d]] {
			return false
		}
	}
	return true
}

// cellRegion is the region of one written cell of a metric on dimIDs: on
// each of them the leaves at or under the member it names; a dimension it
// does not name is unbounded.
func cellRegion(allDims map[string]*rollup.Dimension, dimIDs []string, combo map[string]string) *region {
	r := &region{bound: map[string]map[string]bool{}}
	for _, d := range dimIDs {
		code, ok := combo[d]
		dim := allDims[d]
		if !ok || dim == nil {
			continue
		}
		set := map[string]bool{}
		for _, c := range rollup.LeafDescendants(dim, code) {
			set[c] = true
		}
		if len(set) == 0 {
			set[code] = true
		}
		r.bound[d] = set
	}
	return r
}

// readShape is how a metric reads its dependencies, for project.
type readShape struct {
	// everywhere: what it reads cannot be followed (an unparsed formula, a
	// criteria range read over all its cells).
	everywhere bool
	// moving are the dimensions it reads at members other than the cell's:
	// LOOKUP's and PARENT's dimensions, criteria ranges, the dimensions a
	// reference is pinned along, and time under a time offset.
	moving map[string]bool
	// criteria are its *IFS reads whose every criterion is the cell's own
	// member of one of its dimensions (criteriaReads): a change of their
	// source or ranges reaches the members the ranges name (project).
	criteria []criteriaRead
}

// criteriaRead is one SUMIFS, COUNTIFS, AVERAGEIFS, MAXIFS or MINIFS call
// whose criteria each equal the reading cell's member of a dimension of its
// own: SUMIFS(clf, cl_project, project) adds up, at a project, the cost
// lines whose cl_project names it.
type criteriaRead struct {
	source  string          // the read metric, lower-case ("" for COUNTIFS)
	ranges  []criteriaRange // per criterion
	ownDims []string        // per criterion: the reader's dimension it equals
}

// criteriaRange is a criterion's range: a metric (name, lower-case), a
// dimension of the read metric (dimIDs: the dimension a name stands for), or
// a property of that dimension's members (property, lower-case:
// SUMIFS(cl_plan_base, cost_line.cost_cat, cost_cat)).
type criteriaRange struct {
	name     string
	dimIDs   []string
	property string
}

// criteriaFuncs are the *IFS functions criteriaReads follows: a source then
// (range, criterion) pairs, or (COUNTIFS) the pairs alone.
var criteriaFuncs = map[string]bool{"SUMIFS": true, "COUNTIFS": true, "AVERAGEIFS": true, "MAXIFS": true, "MINIFS": true}

// criteriaReads are formulaText's criteria calls (criteriaRead), ok false
// when it has none or one that is not of that form, or when a metric they
// read is also read elsewhere in the formula (clf + SUMIFS(clf, ...) reads
// every cost line's clf at each project).
func criteriaReads(formulaText string, an *formula.Analysis, byName map[string][]string, readerDims []string) ([]criteriaRead, bool) {
	var out []criteriaRead
	names := map[string]bool{}
	for _, c := range an.DimensionalCalls {
		if strings.EqualFold(c.Func, "LOOKUP") {
			continue
		}
		if !criteriaFuncs[strings.ToUpper(c.Func)] || len(c.Criteria) == 0 {
			return nil, false
		}
		cr := criteriaRead{source: strings.ToLower(c.Source)}
		if cr.source != "" {
			names[cr.source] = true
		}
		for _, a := range c.Criteria {
			id, ok := a.Expr.(*formula.Ident)
			if !ok || (a.Property != "" && len(byName[strings.ToUpper(a.Dim)]) == 0) {
				return nil, false
			}
			own := ""
			for _, d := range byName[strings.ToUpper(id.Name)] {
				if slices.Contains(readerDims, d) {
					own = d
				}
			}
			if own == "" {
				return nil, false
			}
			rng := criteriaRange{name: strings.ToLower(a.Dim), dimIDs: byName[strings.ToUpper(a.Dim)], property: strings.ToLower(a.Property)}
			if len(rng.dimIDs) == 0 {
				names[rng.name] = true
			}
			cr.ranges, cr.ownDims = append(cr.ranges, rng), append(cr.ownDims, own)
		}
		out = append(out, cr)
	}
	if len(out) == 0 || !onlyThroughCriteria(formulaText, names) {
		return nil, false
	}
	return out, true
}

// onlyThroughCriteria reports whether every mention in formulaText of the
// metrics names is a criteria call's source or one of its ranges.
func onlyThroughCriteria(formulaText string, names map[string]bool) bool {
	node, err := formula.Parse(formulaText)
	if err != nil {
		return false
	}
	ok := true
	var walk func(n formula.Node)
	walk = func(n formula.Node) {
		if !ok || n == nil {
			return
		}
		switch x := n.(type) {
		case *formula.Ident:
			if names[strings.ToLower(x.Name)] {
				ok = false
			}
		case *formula.UnaryExpr:
			walk(x.Expr)
		case *formula.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *formula.CallExpr:
			fn := strings.ToUpper(x.Name)
			if !criteriaFuncs[fn] {
				for _, a := range x.Args {
					walk(a)
				}
				return
			}
			first := 1 // the source, then (range, criterion) pairs
			if fn == "COUNTIFS" {
				first = 0
			}
			for i, a := range x.Args {
				_, bare := a.(*formula.Ident)
				through := bare && (i < first || (i-first)%2 == 0)
				if !through {
					walk(a)
				}
			}
		}
	}
	walk(node)
	return ok
}

// shapeOf analyses def's formula. dimIDs are its dimensions.
func shapeOf(def *MetricDef, dimIDs []string, allDims map[string]*rollup.Dimension, dimIDToName map[string]string) readShape {
	an, err := formula.Analyze(def.Formula)
	if err != nil {
		return readShape{everywhere: true}
	}
	byName := map[string][]string{}
	for id, name := range dimIDToName {
		byName[strings.ToUpper(name)] = append(byName[strings.ToUpper(name)], id)
	}
	// Criteria calls over the cell's own members are followed (project);
	// any other criteria range is read over all its cells.
	criteria, followed := criteriaReads(def.Formula, an, byName, dimIDs)
	if len(an.RangeNames) > 0 && !followed {
		return readShape{everywhere: true}
	}
	for _, c := range an.DimensionalCalls {
		if !strings.EqualFold(c.Func, "LOOKUP") && !followed {
			return readShape{everywhere: true}
		}
	}
	sh := readShape{moving: map[string]bool{}, criteria: criteria}
	alongTime := an.UsesTimeSeries || len(an.TimeSums) > 0
	move := func(name string) {
		for _, id := range byName[strings.ToUpper(strings.TrimSpace(name))] {
			sh.moving[id] = true
		}
	}
	for _, ref := range an.References {
		if ref.MinTimeOffset != 0 || ref.MaxTimeOffset != 0 || ref.UnboundedPast || ref.UnboundedFuture {
			alongTime = true
		}
		if ref.Dimensional && len(ref.OverriddenDims) == 0 {
			alongTime = true // the *VALUE family reads along time
		}
		for _, d := range ref.OverriddenDims {
			move(d)
		}
	}
	for _, d := range an.DimensionArgs {
		move(d)
	}
	for _, c := range an.DimensionalCalls {
		for _, d := range c.Dims {
			move(d)
		}
	}
	if alongTime {
		for _, id := range dimIDs {
			if d := allDims[id]; d != nil && d.IsTime {
				sh.moving[id] = true
			}
		}
	}
	return sh
}

// project carries a dependency's changed region onto the cells of the
// metric reading it: a cell's read pins the dimensions both share at the
// cell's own members, so a dimension both have stays bounded unless the
// reader moves along it; the reader's other dimensions are unbounded. A
// formula or rate dependency read above its leaves (the reader lacks one
// of its dimensions, or moves along one) answers from rows its leaves do
// not determine: everywhere.
func project(changed *region, dep *MetricDef, depDims []string, depRule string, reader readShape, readerDims []string, readerRule string,
	groups grouper, ranges rangeValues, props propertyValues) *region {
	if changed == nil {
		return nil
	}
	if reader.everywhere || changed.unbounded() {
		return everywhere()
	}
	out := &region{bound: map[string]map[string]bool{}}
	if exactTotals(depRule, dep) {
		own := make(map[string]bool, len(readerDims))
		for _, d := range readerDims {
			own[d] = true
		}
		for _, d := range depDims {
			if !own[d] || reader.moving[d] {
				return everywhere()
			}
		}
		// The reader's own totals, a formula's, read the dependency's.
		out.aggregates = changed.aggregates && exactTotals(readerRule, nil)
	}
	for _, d := range readerDims {
		if reader.moving[d] {
			continue
		}
		if codes, ok := changed.bound[d]; ok {
			out.bound[d] = codes
			continue
		}
		// A dimension of the reader grouping one the change is bounded on
		// (a project reading its activities): the groups the changed
		// members are in. A project's delete recalculated every project's
		// weighted plan (O002, 2026-12-14).
		if groups == nil {
			continue
		}
		for _, dd := range depDims {
			codes, ok := changed.bound[dd]
			if !ok || dd == d {
				continue
			}
			if up, known := groups(d, dd, codes); known {
				out.bound[d] = up
				break
			}
		}
	}
	// Read through criteria over the cell's own member: the members the
	// ranges name where the change is, before it and after. A project's
	// delete recalculated every project's monthly lines, a SUMIFS over the
	// 566 cost lines (O002, 2026-12-14).
	for _, cr := range reader.criteria {
		depName := strings.ToLower(dep.Name)
		reads := cr.source == depName
		for _, rng := range cr.ranges {
			if rng.name == depName {
				reads = true
			}
		}
		if !reads {
			continue
		}
		for i, rng := range cr.ranges {
			var codes map[string]bool
			known := false
			own := cr.ownDims[i]
			if len(rng.dimIDs) > 0 {
				for _, did := range rng.dimIDs {
					if set, ok := changed.bound[did]; ok {
						codes, known = set, true
						if rng.property != "" {
							// The members of own the changed members'
							// property names.
							codes, known = nil, false
							if props != nil {
								codes, known = props(did, rng.property, set, own)
							}
						}
					}
				}
			} else if ranges != nil {
				codes, known = ranges(rng.name, changed)
			}
			if !known {
				delete(out.bound, own)
				continue
			}
			// With what another read of it bounds there (a grouping): a
			// wider region is always safe.
			if prev, ok := out.bound[own]; ok {
				merged := make(map[string]bool, len(prev)+len(codes))
				for c := range prev {
					merged[c] = true
				}
				for c := range codes {
					merged[c] = true
				}
				codes = merged
			}
			out.bound[own] = codes
		}
	}
	return out
}

// rangeValues is the members a criteria range metric (name, lower-case)
// names at its cells within changed's bounds, before the pass and after;
// known false when they cannot be read (not a text metric).
type rangeValues func(name string, changed *region) (map[string]bool, bool)

// grouper maps codes of dimension below to the members of dimension above
// that group them, through property groupings (groupedCodes); known false
// when above groups below at no level, or a code's group is not known.
type grouper func(above, below string, codes map[string]bool) (map[string]bool, bool)

// groupedCodes is a grouper over allDims: each code's property names its
// group one level up, a member no longer there by what it held (held:
// dimension ID → code → property → value, read before it went). A member
// grouped nowhere (its property empty) is in no group.
func groupedCodes(allDims map[string]*rollup.Dimension, held map[string]map[string]map[string]string) grouper {
	props := map[string]map[string]map[string]string{} // dimension → code → its properties
	propsOf := func(dimID string) map[string]map[string]string {
		if m, ok := props[dimID]; ok {
			return m
		}
		m := map[string]map[string]string{}
		if d := allDims[dimID]; d != nil {
			for _, mem := range d.Members {
				m[mem.Code] = mem.Properties
			}
		}
		props[dimID] = m
		return m
	}
	return func(above, below string, codes map[string]bool) (map[string]bool, bool) {
		chain := rollup.GroupingChain(allDims, above, below)
		if len(chain) < 2 {
			return nil, false
		}
		set := codes
		for i := len(chain) - 1; i > 0; i-- {
			lower, upper := chain[i], chain[i-1]
			prop := allDims[upper].SourceProperty
			members := propsOf(lower)
			next := map[string]bool{}
			for c := range set {
				var group string
				if p, here := members[c]; here {
					group = p[prop]
				} else if was, ok := held[lower][c]; ok {
					group = was[prop]
				} else {
					return nil, false // a member gone, its group not known
				}
				if group != "" {
					next[group] = true
				}
			}
			set = next
		}
		return set, true
	}
}

// propertyValues is the members of the dimension to that the property of
// the dimension dimID's members codes names, as a criterion matches them
// (letter case aside); known false when a member's property is not known.
type propertyValues func(dimID, property string, codes map[string]bool, to string) (map[string]bool, bool)

// memberProperties is a propertyValues over allDims, a member no longer
// there by what it held (held, as groupedCodes').
func memberProperties(allDims map[string]*rollup.Dimension, held map[string]map[string]map[string]string) propertyValues {
	return func(dimID, property string, codes map[string]bool, to string) (map[string]bool, bool) {
		d, target := allDims[dimID], allDims[to]
		if d == nil || target == nil {
			return nil, false
		}
		valueOf := func(props map[string]string) string {
			for k, v := range props {
				if strings.EqualFold(k, property) {
					return v
				}
			}
			return ""
		}
		values := map[string]bool{}
		for c := range codes {
			if m := rollup.FindMember(d, c); m != nil {
				values[strings.ToUpper(valueOf(m.Properties))] = true
			} else if was, ok := held[dimID][c]; ok {
				values[strings.ToUpper(valueOf(was))] = true
			} else {
				return nil, false // a member gone, its property not known
			}
		}
		out := map[string]bool{}
		for _, m := range target.Members {
			if values[strings.ToUpper(m.Code)] {
				out[m.Code] = true
			}
		}
		return out, true
	}
}

// exactTotals reports whether a metric's rows above its leaves are its
// formula's own answers there (agg_rule formula or rate, a calculated
// text), not its leaves combined. dep may be nil (a rule alone).
func exactTotals(rule string, def *MetricDef) bool {
	return rule == string(rollup.AggFormula) || rule == string(rollup.AggRate) || (def != nil && def.Text && !def.IsInput)
}

// coverTest reports whether a combo above the leaves covers part of inc's
// region: on every dimension the region bounds, the member it pins has a
// leaf of the region at or under it. A total that covers none of it reads
// nothing that changed and keeps the value it holds.
func coverTest(inc *increment, allDims map[string]*rollup.Dimension) func(map[string]string) bool {
	if !inc.partial() || inc.in.aggregates {
		return func(map[string]string) bool { return true }
	}
	// A member deleted is under no total any more: which ones it was under
	// is not known, so every total along its dimension covers it.
	anyTotal := map[string]bool{}
	for d, set := range inc.in.bound {
		for c := range set {
			if gone(allDims[d], c) {
				anyTotal[d] = true
				break
			}
		}
	}
	memo := map[string]bool{}
	return func(combo map[string]string) bool {
		for d, set := range inc.in.bound {
			code, pinned := combo[d]
			if !pinned || anyTotal[d] {
				continue
			}
			k := d + "\x00" + code
			hit, ok := memo[k]
			if !ok {
				hit = set[code]
				if dim := allDims[d]; !hit && dim != nil {
					for _, c := range rollup.LeafDescendants(dim, code) {
						if set[c] {
							hit = true
							break
						}
					}
				}
				memo[k] = hit
			}
			if !hit {
				return false
			}
		}
		return true
	}
}

// gone reports whether code is no member of dim: a member deleted since the
// rows naming it were written. Such a row is a leaf row that went with its
// member, not a row above the leaves.
func gone(dim *rollup.Dimension, code string) bool {
	return dim != nil && rollup.FindMember(dim, code) == nil
}

// resultDiff compares the rows a metric writes with the rows it held:
// the keys to delete (changed or gone), the rows to insert (changed or
// new), and the leaf region that changed.
type resultDiff struct {
	del     []string
	ins     []CalcResultRow
	changed *region
}

// diffResults is resultDiff for def over dimIDs. old and oldText are its
// held values and texts by dimKey.
func diffResults(rows []CalcResultRow, old map[string]float64, oldText map[string]string, dimIDs []string, allDims map[string]*rollup.Dimension, kept map[string]bool) resultDiff {
	leaves := make(map[string]map[string]bool, len(dimIDs))
	for _, d := range dimIDs {
		set := map[string]bool{}
		if dim := allDims[d]; dim != nil {
			for _, c := range rollup.LeafCodes(dim) {
				set[c] = true
			}
		}
		leaves[d] = set
	}
	var diff resultDiff
	box := map[string]map[string]bool{}
	aggregates := false
	mark := func(combo map[string]string) {
		if len(combo) != len(dimIDs) {
			aggregates = true // above the leaves
			return
		}
		for _, d := range dimIDs {
			if !leaves[d][combo[d]] && !gone(allDims[d], combo[d]) {
				aggregates = true
				return
			}
		}
		for _, d := range dimIDs {
			if box[d] == nil {
				box[d] = map[string]bool{}
			}
			box[d][combo[d]] = true
		}
		if diff.changed == nil {
			diff.changed = &region{bound: box}
		}
	}
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.kept {
			continue // copied from old: the same, and its key is in kept
		}
		k := dimKey(r.DimMembers)
		seen[k] = true
		v, had := old[k]
		t, hadText := oldText[k]
		same := had && v == r.Value && hadText == (r.Text != nil) && (r.Text == nil || t == *r.Text)
		if same {
			continue
		}
		if had {
			diff.del = append(diff.del, k)
		}
		diff.ins = append(diff.ins, r)
		mark(r.DimMembers)
	}
	for k := range old {
		if seen[k] || kept[k] {
			continue
		}
		diff.del = append(diff.del, k)
		var combo map[string]string
		if json.Unmarshal([]byte(k), &combo) == nil {
			mark(combo)
		}
	}
	if diff.changed == nil && (len(diff.del) > 0 || len(diff.ins) > 0) {
		// Only rows above the leaves changed (a formula total): no leaf
		// box, but a change — a reader above the leaves sees it (project).
		diff.changed = &region{bound: map[string]map[string]bool{}}
		for _, d := range dimIDs {
			diff.changed.bound[d] = map[string]bool{}
		}
	}
	if diff.changed != nil {
		diff.changed.aggregates = aggregates
	}
	return diff
}
