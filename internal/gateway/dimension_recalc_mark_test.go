package gateway

import (
	"testing"
	"time"
)

// A change to a dimension's members marks its revision as awaiting the pass
// it starts, before the request answers, and the mark lifts once the pass
// has run: a workflow condition decided meanwhile waits for it instead of
// reading the values from before the change. Such passes were not marked
// (2026-11-09).
func TestDimensionChangeMarksTheRecalculation(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	state := func() (requested, done int64) {
		t.Helper()
		_ = d.pool.QueryRow(t.Context(), `SELECT requested, done FROM runtime.revision_recalc_state WHERE revision_id=$1::uuid`, d.revID).Scan(&requested, &done)
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if r, dn := state(); dn >= r {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the seeded facts' passes never finished")
		}
		time.Sleep(50 * time.Millisecond)
	}
	before, _ := state()
	d.call("POST", "/api/developer/dimensions/"+d.geoDim+"/members", d.dev, map[string]any{"code": "FR", "label": "France"})
	if after, _ := state(); after <= before {
		t.Fatalf("adding a member left the revision's requested passes at %d (before %d): the pass it starts is not marked", after, before)
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		if r, dn := state(); dn >= r {
			break
		}
		if time.Now().After(deadline) {
			r, dn := state()
			t.Fatalf("the mark never lifted: requested %d, done %d", r, dn)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
