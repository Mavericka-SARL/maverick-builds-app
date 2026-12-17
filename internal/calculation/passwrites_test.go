package calculation_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// TestPassFindingOtherRowsRunsAgainAsBefore: a pass writes behind itself in
// one transaction (passwrites.go), so a write that finds the table holding
// other rows than the pass read — here a second row planted at one cell —
// cannot fall back on its own. The pass is undone and runs again writing
// each metric in a transaction of its own, which replaces such a metric's
// rows whole: afterwards every cell holds one row, at the new value. Without
// the rerun the write behind changed nothing and the cell kept its old value.
func TestPassFindingOtherRowsRunsAgainAsBefore(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	defer calculation.SetHeldMinCells(1)()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f5"
	revID := "00000000-0000-0000-0001-0000000000f5"
	seedModel(t, store, modelID, revID)
	regionID := regionFixture(t, store, ctx, modelID, revID)
	qtyID := insertMetric(t, store, ctx, modelID, revID, "qty", "", true)
	amountID := insertCalc(t, store, ctx, modelID, revID, "amount", "qty * 2")
	insertGridSetup(t, store, ctx, modelID, []string{regionID}, []string{qtyID, amountID})
	for i, region := range []string{"DE", "FR", "US"} {
		insertFact(t, store, ctx, modelID, revID, qtyID, `{"`+regionID+`":"`+region+`"}`, float64(10+i))
	}
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	if err := sched.RecalcSpecific(ctx, modelID, revID, []string{amountID}); err != nil {
		t.Fatal(err)
	}
	de := `{"` + regionID + `":"DE"}`
	// A second, older row at DE: the table holds other rows than any pass
	// wrote.
	if _, err := store.Pool().Exec(ctx, `INSERT INTO runtime.calc_result (model_id, revision_id, dim_members, metric_id, value, calc_at)
		VALUES ($1::uuid, $2::uuid, $3::jsonb, $4::uuid, 999, now() - interval '1 hour')`, modelID, revID, de, amountID); err != nil {
		t.Fatal(err)
	}
	insertFact(t, store, ctx, modelID, revID, qtyID, de, 50)
	if err := sched.RecalcAffectedCells(ctx, modelID, revID, []calculation.ChangedCell{{MetricID: qtyID, Combo: map[string]string{regionID: "DE"}}}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Pool().Query(ctx, `SELECT dim_members::text, value::float8 FROM runtime.calc_result
		WHERE model_id = $1::uuid AND revision_id = $2::uuid AND metric_id = $3::uuid`, modelID, revID, amountID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string][]float64{}
	for rows.Next() {
		var k string
		var v float64
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		got[k] = append(got[k], v)
	}
	if v := got[`{"`+regionID+`": "DE"}`]; len(v) != 1 || v[0] != 100 {
		t.Fatalf("amount at DE = %v, want one row of 100 (qty 50 × 2)", v)
	}
	if v := got["{}"]; len(v) != 1 || v[0] != 100+22+24 {
		t.Fatalf("amount's total = %v, want one row of %v", v, 100+22+24)
	}
}

// TestKeptTextsFollowAChangedInput: a pass keeps the texts it reads across
// passes too (held_cache.go), as it keeps numbers. A text input changed at
// one cell between passes is read again at that cell, so a formula reading
// it sees the new text: a copy served stale would leave the cell at 0.
func TestKeptTextsFollowAChangedInput(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	defer calculation.SetHeldMinCells(1)()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f6"
	revID := "00000000-0000-0000-0001-0000000000f6"
	seedModel(t, store, modelID, revID)
	regionID := regionFixture(t, store, ctx, modelID, revID)
	labelID := insertMetric(t, store, ctx, modelID, revID, "label", "", true)
	if _, err := store.Pool().Exec(ctx, `UPDATE model.metric_def SET format = 'text' WHERE id = $1::uuid`, labelID); err != nil {
		t.Fatal(err)
	}
	flagID := insertCalc(t, store, ctx, modelID, revID, "flag", `IF(label = "big", 1, 0)`)
	insertGridSetup(t, store, ctx, modelID, []string{regionID}, []string{labelID, flagID})
	text := func(region, s string) {
		t.Helper()
		if _, err := store.Pool().Exec(ctx, `INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, text_value)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 0, $5)`, modelID, revID, labelID, `{"`+regionID+`":"`+region+`"}`, s); err != nil {
			t.Fatal(err)
		}
	}
	text("DE", "small")
	text("FR", "big")
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	if err := sched.RecalcSpecific(ctx, modelID, revID, []string{flagID}); err != nil {
		t.Fatal(err)
	}
	// A pass the label does not reach keeps what the first read.
	if err := sched.RecalcAffectedCells(ctx, modelID, revID, []calculation.ChangedCell{{MetricID: labelID, Combo: map[string]string{regionID: "FR"}}}); err != nil {
		t.Fatal(err)
	}
	if got, ok := calcRow(t, store, ctx, modelID, revID, flagID, map[string]string{regionID: "DE"}); !ok || got != 0 {
		t.Fatalf("flag at DE = %v (ok %v), want 0 before the change", got, ok)
	}
	time.Sleep(10 * time.Millisecond) // a later entry: the latest text wins
	text("DE", "big")
	if err := sched.RecalcAffectedCells(ctx, modelID, revID, []calculation.ChangedCell{{MetricID: labelID, Combo: map[string]string{regionID: "DE"}}}); err != nil {
		t.Fatal(err)
	}
	if got, ok := calcRow(t, store, ctx, modelID, revID, flagID, map[string]string{regionID: "DE"}); !ok || got != 1 {
		t.Fatalf("flag at DE = %v (ok %v), want 1: the label's kept text was served stale", got, ok)
	}
	if got, ok := calcRow(t, store, ctx, modelID, revID, flagID, map[string]string{regionID: "FR"}); !ok || got != 1 {
		t.Fatalf("flag at FR = %v (ok %v), want 1", got, ok)
	}
}

// TestKeptDefinitionsFollowMemberChanges: a pass keeps the revision's
// definitions and dimensions for the next ones (kept_defs.go), and reads
// again only the dimensions whose members changed since (member_change). A
// member's property changed, and a member added, between passes are seen
// by the next pass: dimensions kept stale would leave DE at its old weight
// and IT without a value.
func TestKeptDefinitionsFollowMemberChanges(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f7"
	revID := "00000000-0000-0000-0001-0000000000f7"
	seedModel(t, store, modelID, revID)
	regionID := regionFixture(t, store, ctx, modelID, revID)
	wID := insertCalc(t, store, ctx, modelID, revID, "w", "region.weight * 10")
	insertGridSetup(t, store, ctx, modelID, []string{regionID}, []string{wID})
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	recalc := func() {
		t.Helper()
		if err := sched.RecalcSpecific(ctx, modelID, revID, []string{wID}); err != nil {
			t.Fatal(err)
		}
	}
	at := func(code string) (float64, bool) {
		t.Helper()
		return calcRow(t, store, ctx, modelID, revID, wID, map[string]string{regionID: code})
	}
	recalc()
	recalc() // the second pass serves the kept definitions
	if v, ok := at("DE"); !ok || v != 20 {
		t.Fatalf("w at DE = %v (ok %v), want 20", v, ok)
	}
	if _, err := store.Pool().Exec(ctx, `UPDATE model.dimension_member SET properties = properties || '{"weight": "7"}'
		WHERE dimension_id = $1::uuid AND code = 'DE'`, regionID); err != nil {
		t.Fatal(err)
	}
	var emea string
	if err := store.Pool().QueryRow(ctx, `SELECT id::text FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = 'EMEA'`, regionID).Scan(&emea); err != nil {
		t.Fatal(err)
	}
	addMember(t, store, ctx, regionID, "IT", emea, map[string]string{"weight": "4"})
	recalc()
	if v, ok := at("DE"); !ok || v != 70 {
		t.Fatalf("w at DE = %v (ok %v), want 70: the region's members were kept stale", v, ok)
	}
	if v, ok := at("IT"); !ok || v != 40 {
		t.Fatalf("w at IT = %v (ok %v), want 40: the member added was not read", v, ok)
	}
}

// TestPassUpdatesLogTheirCellsAsTheTriggerWould: a pass's update of results
// logs its cells itself and its trigger logs them no more (migration 217).
// The same rows of two metrics — leaves, one-dimension totals at parents
// and the grand total — updated as a pass does and by a plain UPDATE log
// the same runtime.value_change rows: the same metrics, the same groups,
// the same codes. A plain UPDATE after the pass's, in its transaction, is
// logged by the trigger as before. Past 5,000 cells a metric is logged whole.
func TestPassUpdatesLogTheirCellsAsTheTriggerWould(t *testing.T) {
	store, cleanup := setupDB(t)
	defer cleanup()
	ctx := context.Background()
	modelID := "00000000-0000-0000-0000-0000000000f8"
	revID := "00000000-0000-0000-0001-0000000000f8"
	seedModel(t, store, modelID, revID)
	regionID := regionFixture(t, store, ctx, modelID, revID)
	monthID := insertTimeDim(t, store, ctx, modelID, revID, "month")
	months := insertMonths(t, store, ctx, monthID, 3)
	qtyID := insertMetric(t, store, ctx, modelID, revID, "qty", "", true)
	amountID := insertCalc(t, store, ctx, modelID, revID, "amount", "qty * 2")
	feeID := insertCalc(t, store, ctx, modelID, revID, "fee", "amount + 1")
	insertGridSetup(t, store, ctx, modelID, []string{regionID, monthID}, []string{qtyID, amountID, feeID})
	for i, region := range []string{"DE", "FR", "US"} {
		for j, m := range months {
			insertFact(t, store, ctx, modelID, revID, qtyID, factJSON(regionID, region, monthID, m), float64(10*i+j+1))
		}
	}
	sched := calculation.NewScheduler(logger.New("calc-test"), store)
	if err := sched.RecalcSpecific(ctx, modelID, revID, []string{amountID, feeID}); err != nil {
		t.Fatal(err)
	}
	// Every row of both metrics, moved by one.
	rows := map[string][]calculation.CalcResultRow{}
	q, err := store.Pool().Query(ctx, `SELECT metric_id::text, dim_members::text, value::float8 FROM runtime.calc_result
		WHERE revision_id = $1::uuid AND metric_id = ANY($2::uuid[])`, revID, []string{amountID, feeID})
	if err != nil {
		t.Fatal(err)
	}
	keySets := map[int]bool{}
	for q.Next() {
		var m, k string
		var v float64
		if err := q.Scan(&m, &k, &v); err != nil {
			t.Fatal(err)
		}
		members := map[string]string{}
		if err := json.Unmarshal([]byte(k), &members); err != nil {
			t.Fatal(err)
		}
		keySets[len(members)] = true
		rows[m] = append(rows[m], calculation.CalcResultRow{DimMembers: members, Value: v + 1})
	}
	q.Close()
	if !keySets[0] || !keySets[1] || !keySets[2] {
		t.Fatalf("the rows hold key sets of sizes %v, want the total, one-dimension totals and leaves", keySets)
	}
	logged := func(after int64) map[string]string {
		t.Helper()
		out := map[string]string{}
		r, err := store.Pool().Query(ctx, `SELECT metric_id::text, scope::text FROM runtime.value_change
			WHERE model_id = $1::uuid AND seq > $2 ORDER BY seq`, modelID, after)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		for r.Next() {
			var m string
			var sc *string
			if err := r.Scan(&m, &sc); err != nil {
				t.Fatal(err)
			}
			if _, twice := out[m]; twice {
				t.Fatalf("%s logged twice in one write", m)
			}
			out[m] = canonicalScope(t, sc)
		}
		return out
	}
	lastSeq := func() int64 {
		t.Helper()
		var n int64
		if err := store.Pool().QueryRow(ctx, `SELECT coalesce(max(seq), 0) FROM runtime.value_change`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	before := lastSeq()
	if err := calculation.UpdateResultsBehind(ctx, store, modelID, revID, rows, nil); err != nil {
		t.Fatal(err)
	}
	byPass := logged(before)

	before = lastSeq()
	tx, err := store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for m, rs := range rows {
		for _, r := range rs {
			k, _ := json.Marshal(r.DimMembers)
			if _, err := tx.Exec(ctx, `UPDATE runtime.calc_result SET value = value + 1
				WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND dim_members = $3::jsonb`, revID, m, string(k)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// One statement per row here: the trigger's groups, gathered per metric.
	byTrigger := map[string]string{}
	r, err := store.Pool().Query(ctx, `SELECT metric_id::text, scope::text FROM runtime.value_change WHERE model_id = $1::uuid AND seq > $2`, modelID, before)
	if err != nil {
		t.Fatal(err)
	}
	merged := map[string][]string{}
	for r.Next() {
		var m string
		var sc *string
		if err := r.Scan(&m, &sc); err != nil {
			t.Fatal(err)
		}
		merged[m] = append(merged[m], canonicalScope(t, sc))
	}
	r.Close()
	for m, scs := range merged {
		byTrigger[m] = mergeCanonical(t, scs)
	}
	if len(byPass) != 2 {
		t.Fatalf("the pass's update logged %d metrics, want 2: %v", len(byPass), byPass)
	}
	for m, want := range byTrigger {
		if got := mergeCanonical(t, []string{byPass[m]}); got != want {
			t.Errorf("%s: the pass logged\n  %s\nthe trigger\n  %s", m, got, want)
		}
	}

	// After the pass's update, in its transaction, a plain one is logged.
	before = lastSeq()
	one := map[string][]calculation.CalcResultRow{amountID: rows[amountID][:1]}
	if err := calculation.UpdateResultsBehind(ctx, store, modelID, revID, one, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runtime.calc_result SET value = value + 1 WHERE revision_id = $1::uuid AND metric_id = $2::uuid`, revID, feeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if after := logged(before); after[feeID] == "" || after[amountID] == "" {
		t.Fatalf("logged after the pass's update and a plain one: %v, want both metrics", after)
	}

	big := make([]calculation.CalcResultRow, 5001)
	for i := range big {
		big[i] = calculation.CalcResultRow{DimMembers: map[string]string{regionID: fmt.Sprint(i)}}
	}
	if sc := calculation.ValueLogScope(big); sc != nil {
		t.Fatalf("5,001 cells logged as %d bytes of groups, want the metric whole", len(*sc))
	}
	if sc := calculation.ValueLogScope(big[:5000]); sc == nil {
		t.Fatal("5,000 cells logged whole")
	}
}

// canonicalScope is a value_change scope with its groups and codes sorted;
// "whole" for none.
func canonicalScope(t *testing.T, sc *string) string {
	t.Helper()
	if sc == nil {
		return "whole"
	}
	var groups []struct {
		K []string            `json:"k"`
		C map[string][]string `json:"c"`
	}
	if err := json.Unmarshal([]byte(*sc), &groups); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		keys := slices.Clone(g.K)
		sort.Strings(keys)
		parts := []string{strings.Join(keys, ",")}
		for _, k := range keys {
			codes := slices.Clone(g.C[k])
			sort.Strings(codes)
			parts = append(parts, k+"="+strings.Join(codes, ","))
		}
		out = append(out, strings.Join(parts, ";"))
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}

// mergeCanonical unions canonical scopes group by group (codes per key set).
func mergeCanonical(t *testing.T, scs []string) string {
	t.Helper()
	sets := map[string]map[string]map[string]bool{}
	for _, sc := range scs {
		if sc == "whole" {
			return "whole"
		}
		for _, g := range strings.Split(sc, "|") {
			parts := strings.Split(g, ";")
			if sets[parts[0]] == nil {
				sets[parts[0]] = map[string]map[string]bool{}
			}
			for _, kc := range parts[1:] {
				k, codes, _ := strings.Cut(kc, "=")
				if sets[parts[0]][k] == nil {
					sets[parts[0]][k] = map[string]bool{}
				}
				for _, c := range strings.Split(codes, ",") {
					sets[parts[0]][k][c] = true
				}
			}
		}
	}
	var out []string
	for ks, byKey := range sets {
		parts := []string{ks}
		var keys []string
		for k := range byKey {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			var codes []string
			for c := range byKey[k] {
				codes = append(codes, c)
			}
			sort.Strings(codes)
			parts = append(parts, k+"="+strings.Join(codes, ","))
		}
		out = append(out, strings.Join(parts, ";"))
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}
