package rollup

import (
	"slices"
	"testing"
)

// A grouping of a grouping relates to the dimension at its base, one
// grouping at a time: a priority pins the outputs of the objectives whose
// priority it is. Only a direct grouping related before (2026-12-12). The
// reverse direction does not relate, and a cycle of groupings ends.
func TestChainOfGroupingsRelatesToItsBase(t *testing.T) {
	dims := map[string]*Dimension{
		"out": {ID: "out", Members: []Member{
			{Code: "O1", Properties: map[string]string{"objective": "OB1"}},
			{Code: "O2", Properties: map[string]string{"objective": "OB2"}},
			{Code: "O3", Properties: map[string]string{"objective": "OB3"}},
			{Code: "O4"},
		}},
		"obj": {ID: "obj", SourceDimensionID: "out", SourceProperty: "objective", Members: []Member{
			{Code: "OB1", Properties: map[string]string{"priority": "P1"}},
			{Code: "OB2", Properties: map[string]string{"Priority": "P1"}},
			{Code: "OB3", Properties: map[string]string{"priority": "P2"}},
		}},
		"pri": {ID: "pri", SourceDimensionID: "obj", SourceProperty: "priority",
			Members: []Member{{Code: "P1"}, {Code: "P2"}, {Code: "P3"}}},
		// A cycle: each groups the other.
		"a": {ID: "a", SourceDimensionID: "b", SourceProperty: "x", Members: []Member{{Code: "A"}}},
		"b": {ID: "b", SourceDimensionID: "a", SourceProperty: "y", Members: []Member{{Code: "B"}}},
	}
	for _, c := range []struct {
		pin  string
		want []string
	}{{"P1", []string{"O1", "O2"}}, {"P2", []string{"O3"}}, {"P3", []string{}}} {
		got := relate(dims, "out", map[string]string{"pri": c.pin})
		if !slices.Equal(got, c.want) {
			t.Errorf("%s pins outputs %v, want %v", c.pin, got, c.want)
		}
	}
	if got := relate(dims, "obj", map[string]string{"pri": "P1"}); !slices.Equal(got, []string{"OB1", "OB2"}) {
		t.Errorf("P1 pins objectives %v, want [OB1 OB2]", got)
	}
	if !Relates(dims, "out", "pri") || !Relates(dims, "obj", "pri") {
		t.Error("priorities should relate to objectives and to outputs")
	}
	if Relates(dims, "pri", "out") {
		t.Error("outputs do not relate to priorities (the reverse direction)")
	}
	if Relates(dims, "out", "a") || Relates(dims, "a", "out") {
		t.Error("a cycle of groupings relates to nothing outside it")
	}
	if !Relates(dims, "a", "b") || !Relates(dims, "b", "a") {
		t.Error("each grouping of a cycle groups the other directly")
	}
}
