package calculation_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// TestAPassPublishesItsPlanOnItsRequest: a pass following a written cell,
// run for a pending request (WithPendingRecalc), publishes on it the cells
// of each metric it may write: the metric reading the written one at the
// written product only, a LOOKUP of the world total at every product (or not
// known until it runs), the written input itself — and nothing for a metric
// the cell does not reach. A grid read reports the recalculation by that plan
// (internal/gateway/grid_change_scope.go).
func TestAPassPublishesItsPlanOnItsRequest(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f1"
	revID := "00000000-0000-0000-0001-0000000000f1"
	seedModel(t, store, modelID, revID)

	regionID := regionFixture(t, store, ctx, modelID, revID)
	productID := insertDimRev(t, store, ctx, modelID, revID, "product")
	addMember(t, store, ctx, productID, "P1", "", nil)
	addMember(t, store, ctx, productID, "P2", "", nil)
	revenueID := insertMetric(t, store, ctx, modelID, revID, "revenue", "", true)
	costID := insertMetric(t, store, ctx, modelID, revID, "cost", "", true)
	marginID := insertCalc(t, store, ctx, modelID, revID, "margin", "revenue * 0.3")
	shareID := insertCalc(t, store, ctx, modelID, revID, "share", `revenue / LOOKUP(revenue, region, "World")`)
	setMetricField(t, store, ctx, shareID, "agg_rule", "formula")
	costPlusID := insertCalc(t, store, ctx, modelID, revID, "cost_plus", "cost * 1.1")
	insertGridSetup(t, store, ctx, modelID, []string{regionID, productID}, []string{revenueID, costID, marginID, shareID, costPlusID})
	for _, region := range []string{"DE", "FR", "US"} {
		for _, product := range []string{"P1", "P2"} {
			insertFact(t, store, ctx, modelID, revID, revenueID, factJSON(regionID, region, productID, product), 100)
			insertFact(t, store, ctx, modelID, revID, costID, factJSON(regionID, region, productID, product), 40)
		}
	}
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	if err := sched.RecalcSpecific(ctx, modelID, revID, []string{marginID, shareID, costPlusID}); err != nil {
		t.Fatal(err)
	}

	cell := calculation.ChangedCell{MetricID: revenueID, Combo: map[string]string{regionID: "FR", productID: "P2"}}
	seq, err := calculation.RequestRecalcScoped(ctx, store.Pool(), revID, calculation.CellsScope([]calculation.ChangedCell{cell}, nil))
	if err != nil {
		t.Fatal(err)
	}
	insertFact(t, store, ctx, modelID, revID, revenueID, factJSON(regionID, "FR", productID, "P2"), 175)
	if err := sched.RecalcAffectedCells(calculation.WithPendingRecalc(ctx, revID, seq), modelID, revID, []calculation.ChangedCell{cell}); err != nil {
		t.Fatal(err)
	}

	var raw string
	var planned bool
	if err := store.Pool().QueryRow(ctx, `SELECT scope::text, planned FROM runtime.recalc_request WHERE revision_id = $1::uuid AND seq = $2`,
		revID, seq).Scan(&raw, &planned); err != nil {
		t.Fatal(err)
	}
	if !planned {
		t.Fatalf("the request's scope is still the write's cells: %s", raw)
	}
	var plan []struct {
		Metric  string              `json:"m"`
		Box     map[string][]string `json:"b"`
		All     bool                `json:"all"`
		Unknown bool                `json:"unknown"`
	}
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	byID := map[string]int{}
	for i, e := range plan {
		byID[e.Metric] = i
	}
	at := func(name, id string) (map[string][]string, bool) {
		t.Helper()
		i, ok := byID[id]
		if !ok {
			t.Fatalf("%s is not in the plan: %s", name, raw)
		}
		return plan[i].Box, plan[i].All || plan[i].Unknown
	}
	if box, all := at("margin", marginID); all || !slices.Equal(box[productID], []string{"P2"}) || !slices.Equal(box[regionID], []string{"FR"}) {
		t.Fatalf("margin planned at %v (all %v), want FR/P2", box, all)
	}
	// Every region: the box does not bound region (or the plan does not know
	// share yet, or plans every cell) — or, published once share has run
	// (the plan is published off the components' way, 2026-12-16), names what
	// it changed: every leaf region, which reaches a read of any region.
	if box, all := at("share", shareID); !all && len(box[regionID]) != 0 && !slices.Equal(box[regionID], []string{"DE", "FR", "US"}) {
		t.Fatalf("share (a LOOKUP of the world total) planned at regions %v, want every region: %s", box[regionID], raw)
	}
	if box, _ := at("revenue", revenueID); !slices.Equal(box[productID], []string{"P2"}) {
		t.Fatalf("the written input planned at %v, want P2", box)
	}
	if _, ok := byID[costPlusID]; ok {
		t.Fatalf("cost_plus, which the cell does not reach, is in the plan: %s", raw)
	}
}
