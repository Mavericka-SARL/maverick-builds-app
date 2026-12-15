package calculation

import (
	"testing"

	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// A member deleted is no member of its dimension any more. The rows a metric
// held at it are leaf rows that went with it, so they bound what changed at
// its code (diffResults), not "above the leaves"; and since the totals it was
// under are no longer known, every total along its dimension covers it
// (coverTest) — a programme's formula total re-evaluates when one of its
// projects is deleted (2026-12-11).
func TestRegionOfADeletedMember(t *testing.T) {
	proj := &rollup.Dimension{ID: "p", Members: []rollup.Member{
		{Code: "PRG1"}, {Code: "A", ParentCode: "PRG1"}, {Code: "B", ParentCode: "PRG1"},
		{Code: "PRG2"}, {Code: "C", ParentCode: "PRG2"},
	}}
	month := &rollup.Dimension{ID: "m", Members: []rollup.Member{{Code: "M1"}, {Code: "M2"}}}
	allDims := map[string]*rollup.Dimension{"p": proj, "m": month}
	dims := []string{"p", "m"}

	// GONE held rows at M1 and M2; A's row is unchanged.
	old := map[string]float64{
		dimKey(map[string]string{"p": "GONE", "m": "M1"}): 5,
		dimKey(map[string]string{"p": "GONE", "m": "M2"}): 6,
		dimKey(map[string]string{"p": "A", "m": "M1"}):    1,
	}
	rows := []CalcResultRow{{DimMembers: map[string]string{"p": "A", "m": "M1"}, Value: 1}}
	diff := diffResults(rows, old, nil, dims, allDims, nil)
	if len(diff.del) != 2 || len(diff.ins) != 0 {
		t.Fatalf("diff deletes %d and inserts %d rows, want 2 and 0", len(diff.del), len(diff.ins))
	}
	if diff.changed == nil || diff.changed.aggregates {
		t.Fatalf("a deleted member's rows read as a change above the leaves: %+v", diff.changed)
	}
	if got := diff.changed.bound["p"]; len(got) != 1 || !got["GONE"] {
		t.Fatalf("changed bounds the projects at %v, want GONE", got)
	}

	// A total pins PRG2, which GONE may have been under: covered. Without
	// the deleted member, only PRG1 (A's programme) covers A.
	inc := &increment{in: &region{bound: map[string]map[string]bool{"p": {"GONE": true}}}}
	covers := coverTest(inc, allDims)
	for _, code := range []string{"PRG1", "PRG2"} {
		if !covers(map[string]string{"p": code, "m": "M1"}) {
			t.Errorf("the total at %s does not cover a deleted project", code)
		}
	}
	inc = &increment{in: &region{bound: map[string]map[string]bool{"p": {"A": true}}}}
	covers = coverTest(inc, allDims)
	if !covers(map[string]string{"p": "PRG1"}) || covers(map[string]string{"p": "PRG2"}) {
		t.Error("a total covers a project it is not above, or misses one it is above")
	}
}
