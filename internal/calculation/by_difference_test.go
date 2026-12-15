package calculation_test

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// TestDriverChangesWrittenByTheDifferenceAsAWholePassWould: a pass after a
// changed cell writes, for metrics whose totals are sums of their leaves,
// only the region's cells and the totals above them, moved by their change
// (by_difference.go), and reads what earlier passes read or wrote when
// nothing changed it since (held_cache.go). After each of a run of changes
// — values moving, a scenario totalling as its first member, a time-series
// metric among them — what is stored matches a whole recalculation's.
func TestDriverChangesWrittenByTheDifferenceAsAWholePassWould(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f2"
	revID := "00000000-0000-0000-0001-0000000000f2"
	seedModel(t, store, modelID, revID)

	regionID := regionFixture(t, store, ctx, modelID, revID)
	scenarioID := insertDimRev(t, store, ctx, modelID, revID, "scenario")
	addMember(t, store, ctx, scenarioID, "BASE", "", nil)
	addMember(t, store, ctx, scenarioID, "HIGH", "", nil)
	if _, err := store.Pool().Exec(ctx, `UPDATE model.dimension_def SET agg_rule = 'first' WHERE id = $1::uuid`, scenarioID); err != nil {
		t.Fatal(err)
	}
	monthID := insertTimeDim(t, store, ctx, modelID, revID, "month")
	months := insertMonths(t, store, ctx, monthID, 4)

	qtyID := insertMetric(t, store, ctx, modelID, revID, "qty", "", true)
	ids := []string{qtyID}
	for _, c := range []struct{ name, f string }{
		{"amount", "qty * 12.5"},
		{"amount_x", "amount + qty / 3"},
		{"carried", "amount + PREVIOUS(qty)"},
	} {
		ids = append(ids, insertCalc(t, store, ctx, modelID, revID, c.name, c.f))
	}
	insertGridSetup(t, store, ctx, modelID, []string{regionID, scenarioID, monthID}, ids)

	v := 1.0
	for _, region := range []string{"DE", "FR", "US"} {
		for _, sc := range []string{"BASE", "HIGH"} {
			for _, m := range months {
				v += 1.37
				insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, region, scenarioID, sc, monthID, m), v)
			}
		}
	}
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	var calcIDs []string
	if err := store.Pool().QueryRow(ctx, `SELECT array_agg(id::text) FROM model.metric_def WHERE revision_id = $1::uuid AND NOT is_input`, revID).Scan(&calcIDs); err != nil {
		t.Fatal(err)
	}
	if err := sched.RecalcSpecific(ctx, modelID, revID, calcIDs); err != nil {
		t.Fatal(err)
	}

	values := func() map[string]float64 {
		t.Helper()
		out := map[string]float64{}
		for _, line := range resultSnapshot(t, store, ctx, revID) {
			k, val, _ := strings.Cut(line, "=")
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			out[k] = f
		}
		return out
	}
	for i, c := range []struct {
		region, sc string
		month      int
		qty        float64
	}{{"FR", "HIGH", 2, 999.5}, {"FR", "BASE", 1, 12.25}, {"DE", "BASE", 3, 0.5}, {"FR", "HIGH", 2, 40}} {
		combo := map[string]string{regionID: c.region, scenarioID: c.sc, monthID: months[c.month]}
		insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, c.region, scenarioID, c.sc, monthID, months[c.month]), c.qty)
		if err := sched.RecalcAffectedCells(ctx, modelID, revID, []calculation.ChangedCell{{MetricID: qtyID, Combo: combo}}); err != nil {
			t.Fatal(err)
		}
		followed := values()
		if err := sched.RecalcSpecific(ctx, modelID, revID, calcIDs); err != nil {
			t.Fatal(err)
		}
		whole := values()
		bad := 0
		for k, w := range whole {
			g, ok := followed[k]
			if !ok || math.Abs(g-w) > 1e-9*math.Max(1, math.Abs(w)) {
				if bad++; bad <= 5 {
					t.Errorf("change %d: %s followed %v (present %v), whole %v", i, k, g, ok, w)
				}
			}
		}
		for k := range followed {
			if _, ok := whole[k]; !ok {
				if bad++; bad <= 5 {
					t.Errorf("change %d: %s is a row a whole pass does not write", i, k)
				}
			}
		}
		if bad > 0 {
			t.Fatalf("change %d: %d rows differ from a whole recalculation", i, bad)
		}
	}
}
