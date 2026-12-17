package calculation

import (
	"testing"

	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// A change at cost lines reaches, through a grouping of them by a property,
// only the groups those lines are in — a deleted line by the property it
// held before it went — and, through a SUMIFS whose criterion is the cell's
// own member, only the members the range names there. Both used to reach
// every group and every member: a project's delete recalculated every
// project's weighted plan and monthly lines (O002, 2026-12-14).
func TestChangeFollowsGroupingsAndCriteria(t *testing.T) {
	line := &rollup.Dimension{ID: "line", Members: []rollup.Member{
		{Code: "L1", Properties: map[string]string{"geo": "UK"}},
		{Code: "L2", Properties: map[string]string{"geo": "DE"}},
	}}
	group := &rollup.Dimension{ID: "lg", SourceDimensionID: "line", SourceProperty: "geo",
		Members: []rollup.Member{{Code: "UK"}, {Code: "DE"}, {Code: "US"}}}
	geo := &rollup.Dimension{ID: "geo", Members: []rollup.Member{{Code: "UK"}, {Code: "DE"}, {Code: "US"}}}
	month := &rollup.Dimension{ID: "m", Members: []rollup.Member{{Code: "M1"}, {Code: "M2"}}}
	allDims := map[string]*rollup.Dimension{"line": line, "lg": group, "geo": geo, "m": month}
	names := map[string]string{"line": "cost_line", "lg": "line_geo", "geo": "geography", "m": "month"}
	clf := &MetricDef{ID: "clf", Name: "clf", AggRule: "sum"}

	// L1 is there; L9 went, holding geo US.
	changed := &region{bound: map[string]map[string]bool{"line": {"L1": true, "L9": true}, "m": {"M2": true}}}
	held := map[string]map[string]map[string]string{"line": {"L9": {"geo": "US"}}}
	grpReader := &MetricDef{ID: "grp", Name: "grp", Formula: "clf", AggRule: "sum"}
	shape := shapeOf(grpReader, []string{"lg", "m"}, allDims, names)
	got := project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"lg", "m"}, "sum", groupedCodes(allDims, held), nil, nil)
	if g := got.bound["lg"]; len(g) != 2 || !g["UK"] || !g["US"] {
		t.Errorf("through the grouping: groups %v, want UK (L1's) and US (what the deleted L9 held)", g)
	}
	if m := got.bound["m"]; len(m) != 1 || !m["M2"] {
		t.Errorf("through the grouping: months %v, want M2 as changed", m)
	}
	// A deleted line whose group is not known reaches every group.
	got = project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"lg", "m"}, "sum", groupedCodes(allDims, nil), nil, nil)
	if _, bounded := got.bound["lg"]; bounded {
		t.Errorf("a deleted line's group unknown, yet the groups are bounded: %v", got.bound["lg"])
	}

	// SUMIFS(clf, cl_geo, geography): the members cl_geo names at the
	// changed lines.
	sumifs := &MetricDef{ID: "pick", Name: "pick", Formula: "SUMIFS(clf, cl_geo, geography)", AggRule: "sum"}
	shape = shapeOf(sumifs, []string{"geo", "m"}, allDims, names)
	if shape.everywhere || len(shape.criteria) != 1 {
		t.Fatalf("SUMIFS over the cell's own member is not followed: %+v", shape)
	}
	ranges := func(name string, _ *region) (map[string]bool, bool) {
		if name != "cl_geo" {
			return nil, false
		}
		return map[string]bool{"DE": true}, true
	}
	got = project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"geo", "m"}, "sum", nil, ranges, nil)
	if g := got.bound["geo"]; len(g) != 1 || !g["DE"] {
		t.Errorf("through the criteria: members %v, want DE", g)
	}
	unknown := func(string, *region) (map[string]bool, bool) { return nil, false }
	got = project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"geo", "m"}, "sum", nil, unknown, nil)
	if _, bounded := got.bound["geo"]; bounded {
		t.Errorf("the range's values unknown, yet the members are bounded: %v", got.bound["geo"])
	}

	// SUMIFS(clf, cost_line.geo, geography): the members the changed lines'
	// property names, a deleted line's by what it held, letter case aside.
	// It used to reach every member: a cost line's change recalculated 912
	// cells of a project × category plan (2026-12-16).
	byProp := &MetricDef{ID: "bp", Name: "bp", Formula: "SUMIFS(clf, cost_line.geo, geography)", AggRule: "sum"}
	shape = shapeOf(byProp, []string{"geo", "m"}, allDims, names)
	if shape.everywhere || len(shape.criteria) != 1 {
		t.Fatalf("SUMIFS over a property range is not followed: %+v", shape)
	}
	heldLower := map[string]map[string]map[string]string{"line": {"L9": {"Geo": "us"}}}
	got = project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"geo", "m"}, "sum", nil, nil, memberProperties(allDims, heldLower))
	if g := got.bound["geo"]; len(g) != 2 || !g["UK"] || !g["US"] {
		t.Errorf("through a property range: members %v, want UK (L1's) and US (what the deleted L9 held)", g)
	}
	if m := got.bound["m"]; len(m) != 1 || !m["M2"] {
		t.Errorf("through a property range: months %v, want M2 as changed", m)
	}
	got = project(changed, clf, []string{"line", "m"}, "sum", shape, []string{"geo", "m"}, "sum", nil, nil, memberProperties(allDims, nil))
	if _, bounded := got.bound["geo"]; bounded {
		t.Errorf("a deleted line's property unknown, yet the members are bounded: %v", got.bound["geo"])
	}
	unbounded := &region{bound: map[string]map[string]bool{"m": {"M2": true}}}
	got = project(unbounded, clf, []string{"line", "m"}, "sum", shape, []string{"geo", "m"}, "sum", nil, nil, memberProperties(allDims, held))
	if _, bounded := got.bound["geo"]; bounded {
		t.Errorf("a change at every line, yet the members are bounded: %v", got.bound["geo"])
	}

	// clf read outside the SUMIFS too: at each member it reads every line.
	for _, f := range []string{"clf + SUMIFS(clf, cl_geo, geography)", "SUMIF(cl_geo, geography, clf)"} {
		if s := shapeOf(&MetricDef{ID: "x", Name: "x", Formula: f, AggRule: "sum"}, []string{"geo", "m"}, allDims, names); !s.everywhere {
			t.Errorf("%s: followed, want read everywhere", f)
		}
	}
}

// A metric reading one removed dimension is no reader of another removed in
// the same pass: deleting a project with its activities and cost lines
// started every metric reading activities everywhere for the cost lines.
func TestRemovalSeedsFollowEachDimensionsReaders(t *testing.T) {
	act := &rollup.Dimension{ID: "act", Members: []rollup.Member{{Code: "A1"}}}
	line := &rollup.Dimension{ID: "line", Members: []rollup.Member{{Code: "L1"}}}
	allDims := map[string]*rollup.Dimension{"act": act, "line": line}
	weight := &MetricDef{ID: "w", Name: "a_weight", Formula: `activity.weight`, AggRule: "sum"}
	inc := &incremental{
		allDims:      allDims,
		metricDimIDs: map[string][]string{"w": {"act"}},
		dimIDToName:  map[string]string{"act": "activity", "line": "cost_line"},
		defs:         map[string]*MetricDef{"w": weight},
		changed:      map[string]*region{},
		shapes:       map[string]readShape{},
		req: passRequest{
			removed:        map[string][]string{"act": {"A9"}, "line": {"L9"}},
			readers:        []string{"w"},
			removedReaders: map[string][]string{"act": {"w"}},
		},
	}
	inc.removalSeeds()
	seed := inc.seeds["w"]
	if seed == nil || seed.unbounded() {
		t.Fatalf("a_weight starts %+v, want at the activity removed only", seed)
	}
	if got := seed.bound["act"]; len(got) != 1 || !got["A9"] {
		t.Errorf("a_weight starts at activities %v, want A9", got)
	}
}
