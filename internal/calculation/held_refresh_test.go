package calculation_test

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// TestKeptValuesFollowAnotherGatewaysWrites: two gateways on one database
// each keep the values their passes read or wrote (held_cache.go). A pass on
// the other gateway writes cells this one keeps; the next pass here reads
// again only the cells the change log names, and what it then stores matches
// a whole recalculation's — a copy served stale would carry the other
// gateway's change to nothing downstream.
func TestKeptValuesFollowAnotherGatewaysWrites(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	defer calculation.SetHeldMinCells(1)()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f3"
	revID := "00000000-0000-0000-0001-0000000000f3"
	seedModel(t, store, modelID, revID)

	regionID := regionFixture(t, store, ctx, modelID, revID)
	monthID := insertTimeDim(t, store, ctx, modelID, revID, "month")
	months := insertMonths(t, store, ctx, monthID, 4)
	qtyID := insertMetric(t, store, ctx, modelID, revID, "qty", "", true)
	ids := []string{qtyID,
		insertCalc(t, store, ctx, modelID, revID, "amount", "qty * 12.5"),
		insertCalc(t, store, ctx, modelID, revID, "amount_x", "amount * 2 + 1")}
	insertGridSetup(t, store, ctx, modelID, []string{regionID, monthID}, ids)
	fact := func(region string, m int, v float64) {
		insertFact(t, store, ctx, modelID, revID, qtyID,
			`{"`+regionID+`":"`+region+`","`+monthID+`":"`+months[m]+`"}`, v)
	}
	v := 1.0
	for _, region := range []string{"DE", "FR", "US"} {
		for m := range months {
			v += 1.37
			fact(region, m, v)
		}
	}
	here := calculation.NewScheduler(logger.New("calc-test"), store)
	otherPool, err := pgxpool.New(ctx, store.Pool().Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer otherPool.Close()
	other := calculation.NewScheduler(logger.New("calc-test"), calculation.NewStore(otherPool))
	var calcIDs []string
	if err := store.Pool().QueryRow(ctx, `SELECT array_agg(id::text) FROM model.metric_def WHERE revision_id = $1::uuid AND NOT is_input`, revID).Scan(&calcIDs); err != nil {
		t.Fatal(err)
	}
	if err := here.RecalcSpecific(ctx, modelID, revID, calcIDs); err != nil {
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
	change := func(s *calculation.Scheduler, region string, m int, qty float64) {
		t.Helper()
		fact(region, m, qty)
		combo := map[string]string{regionID: region, monthID: months[m]}
		if err := s.RecalcAffectedCells(ctx, modelID, revID, []calculation.ChangedCell{{MetricID: qtyID, Combo: combo}}); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		other  bool
		region string
		month  int
		qty    float64
	}{{false, "FR", 1, 50}, {true, "FR", 2, 999.5}, {false, "DE", 0, 7}, {true, "US", 3, 0.25}, {true, "FR", 2, 3}, {false, "FR", 2, 11}} {
		s := here
		if c.other {
			s = other
		}
		change(s, c.region, c.month, c.qty)
		followed := values()
		if err := here.RecalcSpecific(ctx, modelID, revID, calcIDs); err != nil {
			t.Fatal(err)
		}
		whole := values()
		bad := 0
		for k, w := range whole {
			if g, ok := followed[k]; !ok || math.Abs(g-w) > 1e-9*math.Max(1, math.Abs(w)) {
				if bad++; bad <= 5 {
					t.Errorf("change %d: %s followed %v (present %v), whole %v", i, k, g, ok, w)
				}
			}
		}
		if len(followed) != len(whole) {
			t.Errorf("change %d: %d rows followed, %d whole", i, len(followed), len(whole))
		}
		if bad > 0 {
			t.Fatalf("change %d: %d rows differ from a whole recalculation", i, bad)
		}
	}
}
