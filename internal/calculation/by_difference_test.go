package calculation_test

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/timedim"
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

	for i, c := range []struct {
		region, sc string
		month      int
		qty        float64
	}{{"FR", "HIGH", 2, 999.5}, {"FR", "BASE", 1, 12.25}, {"DE", "BASE", 3, 0.5}, {"FR", "HIGH", 2, 40}} {
		combo := map[string]string{regionID: c.region, scenarioID: c.sc, monthID: months[c.month]}
		insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, c.region, scenarioID, c.sc, monthID, months[c.month]), c.qty)
		followedAsWhole(t, store, ctx, sched, modelID, revID, calcIDs, i, []calculation.ChangedCell{{MetricID: qtyID, Combo: combo}})
	}
}

// followedAsWhole runs the pass following changed, then a whole
// recalculation of calcIDs, and fails where what the two stored differs.
func followedAsWhole(t *testing.T, store *calculation.Store, ctx context.Context, sched *calculation.Scheduler,
	modelID, revID string, calcIDs []string, i int, changed []calculation.ChangedCell,
) {
	t.Helper()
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
	if err := sched.RecalcAffectedCells(ctx, modelID, revID, changed); err != nil {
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

// TestEdgeTotalsWrittenByTheDifferenceAsAWholePassWould: a time-series
// metric whose time_summary is last or first is written by the difference
// too (edgeOverTime): a stored row leaving time open, or at an aggregate
// period, is its leaves' sum at its edge period, and a changed cell moves it
// only there. Quarters under halves under a year; regions under EMEA and
// AMER; a scenario totalling as its first member; US without a quantity in
// Q4 and FR's HIGH case without one in Q1, so rows' edges differ. After each
// change — at an edge and away from one, in each case — what is stored
// matches a whole recalculation's, and the metrics took this path.
func TestEdgeTotalsWrittenByTheDifferenceAsAWholePassWould(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f3"
	revID := "00000000-0000-0000-0001-0000000000f3"
	seedModel(t, store, modelID, revID)

	regionID := regionFixture(t, store, ctx, modelID, revID)
	scenarioID := insertDimRev(t, store, ctx, modelID, revID, "scenario")
	addMember(t, store, ctx, scenarioID, "BASE", "", nil)
	addMember(t, store, ctx, scenarioID, "HIGH", "", nil)
	if _, err := store.Pool().Exec(ctx, `UPDATE model.dimension_def SET agg_rule = 'first' WHERE id = $1::uuid`, scenarioID); err != nil {
		t.Fatal(err)
	}
	var periodID string
	if err := store.Pool().QueryRow(ctx, `
		INSERT INTO model.dimension_def (model_id, revision_id, name, dimension_type, time_granularity, fiscal_year_start_month)
		VALUES ($1::uuid, $2::uuid, 'period', 'time', 'quarter', 1) RETURNING id::text`, modelID, revID).Scan(&periodID); err != nil {
		t.Fatal(err)
	}
	tx, err := store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	member := func(code, parent string, quarter int) string {
		var id string
		var err error
		if quarter < 0 {
			err = tx.QueryRow(ctx, `INSERT INTO model.dimension_member (dimension_id, code, label, parent_member_id)
				VALUES ($1::uuid, $2, $2, NULLIF($3, '')::uuid) RETURNING id::text`, periodID, code, parent).Scan(&id)
		} else {
			err = tx.QueryRow(ctx, `INSERT INTO model.dimension_member (dimension_id, code, label, parent_member_id, period_start, period_end, time_index)
				VALUES ($1::uuid, $2, $2, $3::uuid, make_date(2026, $4 * 3 + 1, 1), (make_date(2026, $4 * 3 + 1, 1) + interval '3 months' - interval '1 day')::date, 0)
				RETURNING id::text`, periodID, code, parent, quarter).Scan(&id)
		}
		if err != nil {
			t.Fatalf("add %s: %v", code, err)
		}
		return id
	}
	fy := member("FY26", "", -1)
	h1, h2 := member("H1", fy, -1), member("H2", fy, -1)
	for i, q := range []string{"Q1", "Q2", "Q3", "Q4"} {
		parent := h1
		if i >= 2 {
			parent = h2
		}
		member(q, parent, i)
	}
	if err := timedim.ValidateAndReindex(ctx, tx, periodID); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	quarters := []string{"Q1", "Q2", "Q3", "Q4"}

	qtyID := insertMetric(t, store, ctx, modelID, revID, "qty", "", true)
	ids := []string{qtyID}
	for _, c := range []struct{ name, f, summary string }{
		{"amount", "qty * 12.5", "sum"},
		{"cum", "CUMULATE(amount)", "last"},
		{"cum_first", "CUMULATE(qty)", "first"},
		{"carried", "amount + PREVIOUS(qty)", "last"},
		{"carried_first", "amount + PREVIOUS(qty)", "first"},
	} {
		id := insertCalc(t, store, ctx, modelID, revID, c.name, c.f)
		if _, err := store.Pool().Exec(ctx, `UPDATE model.metric_def SET time_summary = $2 WHERE id = $1::uuid`, id, c.summary); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	insertGridSetup(t, store, ctx, modelID, []string{regionID, scenarioID, periodID}, ids)

	v := 1.0
	for _, region := range []string{"DE", "FR", "US"} {
		for _, sc := range []string{"BASE", "HIGH"} {
			for qi, q := range quarters {
				if region == "US" && qi == 3 || region == "FR" && sc == "HIGH" && qi == 0 {
					continue
				}
				v += 1.37
				insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, region, scenarioID, sc, periodID, q), v)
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

	before := calculation.EdgesByDifference()
	changes := []struct {
		region, sc string
		quarter    int
		qty        float64
	}{
		{"US", "BASE", 2, 40.5}, // US's last quarter: its rows' edge
		{"DE", "BASE", 3, 7.25}, // the year's last quarter
		{"FR", "HIGH", 1, 99},   // FR HIGH's first quarter
		{"DE", "HIGH", 0, 3},    // the first quarter, a case the totals do not read
		{"FR", "BASE", 1, 0.5},  // inside H1, at no edge of the year
		{"US", "BASE", 2, 41},
	}
	for i, c := range changes {
		combo := map[string]string{regionID: c.region, scenarioID: c.sc, periodID: quarters[c.quarter]}
		insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, c.region, scenarioID, c.sc, periodID, quarters[c.quarter]), c.qty)
		followedAsWhole(t, store, ctx, sched, modelID, revID, calcIDs, i, []calculation.ChangedCell{{MetricID: qtyID, Combo: combo}})
	}
	// Each change wrote cum, cum_first, carried and carried_first so.
	if n := calculation.EdgesByDifference() - before; n < int64(4*len(changes)) {
		t.Fatalf("%d metrics written by the difference at their edges, want at least %d: they took the whole path", n, 4*len(changes))
	}
}
