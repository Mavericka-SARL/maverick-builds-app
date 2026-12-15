package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// Deleting records of a table that keeps a dimension — one by one and in
// bulk (POST /api/records/delete), with the records naming them going by a
// cascade rule — withdraws what they posted where they posted it and runs
// one pass following the members that went (calculation.RecalcMembersRemoved):
// the metrics placed on the dimension drop their cells there, a time-series
// one too, a formula-total one re-evaluates its totals, and a SUMIFS and a
// COUNTIFS over the members follow. The test that this is safe: after each
// delete every calculated row is exactly what a full recalculation computes,
// and a remaining line's rows are not rewritten. Deleting one project of a
// planning model had run a whole recalculation and one per dimension, and
// rewritten each posted metric's every total once per posting (2026-12-11).
func TestDeletedMembersRecalculateOnlyWhatTheyReach(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()
	lineDim := idOf(d.call("POST", "/api/developer/dimensions", d.dev, map[string]any{"name": "cost_line", "revision_id": d.revID}))
	for _, p := range []struct{ name, typ string }{{"quantity", "number"}, {"rate", "number"}, {"geo", "text"}} {
		d.call("POST", "/api/developer/dimensions/"+lineDim+"/properties", d.dev, map[string]any{"name": p.name, "data_type": p.typ})
	}
	lines := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{
		"name": "cost_lines", "label": "Cost lines", "edit_access": "everyone",
		"fields": []map[string]any{
			{"name": "code", "label": "Line", "type": "text", "code": true, "core": true},
			{"name": "name", "label": "Name", "type": "text", "required": true},
			{"name": "quantity", "label": "Quantity", "type": "number"},
			{"name": "rate", "label": "Rate", "type": "number"},
			{"name": "geo", "label": "Country", "type": "text"},
		},
		"keeps_dimension_id": lineDim, "member_label_field": "name",
	}))
	entries := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{
		"name": "line_entries", "label": "Line entries", "edit_access": "everyone",
		"fields": []map[string]any{
			{"name": "line", "label": "Line", "type": "dimension", "required": true, "dimension_id": lineDim, "on_delete": "cascade"},
			{"name": "period", "label": "Period", "type": "dimension", "required": true, "dimension_id": d.periodDim},
			{"name": "amount", "label": "Amount", "type": "number", "required": true},
		},
	}))
	metric := func(name, formula, rule string, input bool) string {
		body := map[string]any{"name": name, "formula": formula, "agg_rule": rule, "format": "number", "revision_id": d.revID, "is_input": input}
		st, raw := d.req("POST", "/api/developer/metrics", d.dev, body)
		if st != 200 && st != 201 {
			t.Fatalf("create %s: %d %s", name, st, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out["id"].(string)
	}
	grid := func(name string, dims ...string) string {
		g := idOf(d.call("POST", "/api/developer/grids", d.dev, map[string]any{"name": name, "revision_id": d.revID}))
		for _, dim := range dims {
			d.call("POST", "/api/developer/grids/"+g+"/dimensions/"+dim, d.dev, nil)
		}
		return g
	}
	byLine := grid("Cost lines by quarter", lineDim, d.periodDim)
	byGeo := grid("By country", d.geoDim, d.periodDim)
	ids := map[string]string{}
	ids["posted"] = metric("posted", "", "sum", true)
	d.call("POST", "/api/developer/grids/"+byLine+"/metrics/"+ids["posted"], d.dev, nil)
	for _, m := range []struct{ grid, name, formula, rule string }{
		{byLine, "cl_amt", "cost_line.quantity * cost_line.rate", "sum"},
		{byLine, "clf", "cl_amt + LAG(cl_amt, 1, 0) + posted", "sum"}, // the time-series path
		{byLine, "cl_share", "clf / (cl_amt + 1)", "formula"},         // totals of its own
		{byGeo, "geo_lines", "SUMIFS(clf, cost_line.geo, geography)", "sum"},
		{byGeo, "geo_double", "geo_lines * 2", "sum"},
		{byGeo, "geo_count", "COUNTIFS(cost_line.geo, geography)", "sum"},
	} {
		ids[m.name] = metric(m.name, m.formula, m.rule, false)
		d.call("POST", "/api/developer/grids/"+m.grid+"/metrics/"+ids[m.name], d.dev, nil)
	}
	// A pick-list range: each line's country as a member key, and a SUMIFS
	// over it, followed through the keys (O002).
	if st, raw := d.req("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "cl_geo", "formula": "cost_line.geo", "agg_rule": "none",
		"format": "picklist", "picklist_dimension_id": d.geoDim, "revision_id": d.revID}); st != 200 && st != 201 {
		t.Fatalf("create cl_geo: %d %s", st, raw)
	} else {
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		ids["cl_geo"] = out["id"].(string)
	}
	d.call("POST", "/api/developer/grids/"+byLine+"/metrics/"+ids["cl_geo"], d.dev, nil)
	ids["geo_pick"] = metric("geo_pick", "SUMIFS(clf, cl_geo, geography)", "sum", false)
	d.call("POST", "/api/developer/grids/"+byGeo+"/metrics/"+ids["geo_pick"], d.dev, nil)
	if st, raw := d.req("POST", "/api/developer/form-integrations", d.dev, map[string]any{
		"form_id": entries, "grid_id": "", "name": "Post entries", "source_field": "amount",
		"target_metric_id": ids["posted"], "aggregation": "sum", "live_posting": true,
		"dimension_mappings": map[string]string{lineDim: "line", d.periodDim: "period"},
	}); st != 200 && st != 201 {
		t.Fatalf("mapping: %d %s", st, raw)
	}
	names := map[string]string{}
	var calcIDs []string
	for n, id := range ids {
		names[id] = n
		if n != "posted" {
			calcIDs = append(calcIDs, id)
		}
	}

	geos := []string{"UK", "DE", "US", "CA"}
	quarters := []string{"Q1", "Q2", "Q3", "Q4"}
	rng := rand.New(rand.NewSource(11))
	recs := map[string]string{}
	var entryIDs []string
	for i := 1; i <= 12; i++ {
		code := fmt.Sprintf("CL%02d", i)
		recs[code] = idOf(d.call("POST", "/api/forms/"+lines+"/records", d.dev, map[string]any{"data": map[string]any{
			"code": code, "name": "Line " + code, "quantity": float64(1 + rng.Intn(50)), "rate": float64(10 + rng.Intn(90)), "geo": geos[rng.Intn(len(geos))],
		}}))
		for j := 0; j < 2; j++ {
			entryIDs = append(entryIDs, idOf(d.call("POST", "/api/forms/"+entries+"/records", d.dev, map[string]any{"data": map[string]any{
				"line": code, "period": quarters[rng.Intn(4)], "amount": float64(100 * (1 + rng.Intn(9))),
			}})))
		}
	}

	// A grouping of the lines by their country, and a metric reading clf
	// through it: a deleted line's change reaches the group it was in (the
	// property read before it went), not every group (O002).
	lineGeo := idOf(d.call("POST", "/api/developer/dimensions", d.dev, map[string]any{"name": "line_geo", "revision_id": d.revID,
		"source_dimension_id": lineDim, "source_property": "geo", "derive_members": true}))
	byGroup := grid("By line country", lineGeo, d.periodDim)
	ids["grp_lines"] = metric("grp_lines", "clf", "sum", false)
	d.call("POST", "/api/developer/grids/"+byGroup+"/metrics/"+ids["grp_lines"], d.dev, nil)
	names[ids["grp_lines"]], names[ids["cl_geo"]], names[ids["geo_pick"]] = "grp_lines", "cl_geo", "geo_pick"
	calcIDs = append(calcIDs, ids["grp_lines"])

	sched := calculation.NewScheduler(logger.New("test"), calculation.NewStore(d.pool))
	full := func() {
		t.Helper()
		if err := sched.RecalcSpecific(ctx, d.modelID, d.revID, calcIDs); err != nil {
			t.Fatalf("full recalculation: %v", err)
		}
	}
	// settled waits for the recalculation a delete left to run after it
	// answered (flushDeleteBatch).
	settled := func() {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			var pending bool
			_ = d.pool.QueryRow(ctx, `SELECT requested > done FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, d.revID).Scan(&pending)
			if !pending {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the recalculation after the delete is still pending after 60 s")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	type row struct {
		value float64
		at    time.Time
	}
	snap := func() map[string]row {
		t.Helper()
		all := append([]string{ids["posted"]}, calcIDs...)
		rows, err := d.pool.Query(ctx, `
			SELECT DISTINCT ON (metric_id, dim_members) metric_id::text || ' ' || dim_members::text, value::float8, calc_at
			FROM runtime.calc_result WHERE revision_id = $1::uuid AND metric_id::text = ANY($2::text[])
			ORDER BY metric_id, dim_members, calc_at DESC`, d.revID, all)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]row{}
		for rows.Next() {
			var k string
			var r row
			if err := rows.Scan(&k, &r.value, &r.at); err != nil {
				t.Fatal(err)
			}
			out[k] = r
		}
		return out
	}
	same := func(label string) {
		t.Helper()
		incremental := snap()
		full()
		whole := snap()
		bad := 0
		for k, w := range whole {
			if g, ok := incremental[k]; !ok || !sameValue(g.value, w.value) {
				if bad++; bad <= 5 {
					t.Errorf("%s: %s%s incremental %v (present %v), full %v", label, names[k[:36]], k[36:], g.value, ok, w.value)
				}
			}
		}
		for k := range incremental {
			if _, ok := whole[k]; !ok {
				if bad++; bad <= 5 {
					t.Errorf("%s: %s%s is a row the full recalculation does not have", label, names[k[:36]], k[36:])
				}
			}
		}
		if bad > 0 {
			t.Fatalf("%s: %d rows differ from a full recalculation", label, bad)
		}
	}
	key := func(metricName, line, period string) string {
		dm, _ := json.Marshal(map[string]string{lineDim: line, d.periodDim: period})
		var canon string
		if err := d.pool.QueryRow(ctx, `SELECT $1::jsonb::text`, string(dm)).Scan(&canon); err != nil {
			t.Fatal(err)
		}
		return ids[metricName] + " " + canon
	}
	posted := func(line string) float64 {
		t.Helper()
		var n float64
		if err := d.pool.QueryRow(ctx, `SELECT COALESCE(sum(value), 0)::float8 FROM runtime.fact_input WHERE metric_id = $1::uuid AND dim_members->>$2 = $3`,
			ids["posted"], lineDim, line).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	settled()
	full()
	if posted("CL03") == 0 {
		t.Fatal("CL03's entries posted nothing: the test would show nothing")
	}

	// One line, with its entries: its cells go, another line's are not
	// rewritten, nor the rows of another country's group or SUMIFS.
	var geo03 string
	if err := d.pool.QueryRow(ctx, `SELECT data->>'geo' FROM runtime.form_record WHERE id = $1::uuid`, recs["CL03"]).Scan(&geo03); err != nil {
		t.Fatal(err)
	}
	other := "UK"
	if geo03 == "UK" {
		other = "DE"
	}
	at := func(metricName, dimID, code, period string) string {
		dm, _ := json.Marshal(map[string]string{dimID: code, d.periodDim: period})
		var canon string
		if err := d.pool.QueryRow(ctx, `SELECT $1::jsonb::text`, string(dm)).Scan(&canon); err != nil {
			t.Fatal(err)
		}
		return ids[metricName] + " " + canon
	}
	before := snap()
	if st, raw := d.req("DELETE", "/api/records/"+recs["CL03"], d.dev, nil); st != http.StatusOK {
		t.Fatalf("delete CL03: %d %s", st, raw)
	}
	settled()
	after := snap()
	if a, b := after[key("clf", "CL05", "Q3")], before[key("clf", "CL05", "Q3")]; !a.at.Equal(b.at) {
		t.Errorf("clf at CL05/Q3 was rewritten by deleting CL03 (%v → %v)", b.at, a.at)
	}
	if _, ok := after[key("clf", "CL03", "Q3")]; ok {
		t.Error("clf still holds CL03/Q3 after CL03 was deleted")
	}
	for _, m := range []struct{ name, dim string }{{"grp_lines", lineGeo}, {"geo_pick", d.geoDim}} {
		for _, q := range quarters {
			k := at(m.name, m.dim, other, q)
			b, had := before[k]
			if a := after[k]; had && !a.at.Equal(b.at) {
				t.Errorf("%s at %s/%s was rewritten by deleting a line of %s (%v → %v)", m.name, other, q, geo03, b.at, a.at)
			}
		}
	}
	if n := posted("CL03"); n != 0 {
		t.Errorf("posted still holds %v at CL03", n)
	}
	same("CL03 deleted")

	// One that cannot be deleted refuses them all.
	st, raw := d.req("POST", "/api/records/delete", d.dev, map[string]any{"ids": []string{recs["CL05"], "00000000-0000-0000-0000-000000000000"}})
	if st != http.StatusConflict {
		t.Fatalf("bulk delete naming a missing record: %d %s, want 409", st, raw)
	}
	if st, _ := d.req("GET", "/api/records/"+recs["CL05"], d.dev, nil); st != http.StatusOK {
		t.Fatalf("CL05 is gone after a refused bulk delete (%d)", st)
	}

	// Lines and an entry of a third line, in one request: one
	// recalculation.
	var entryOfCL09 string
	for _, id := range entryIDs {
		var line string
		if err := d.pool.QueryRow(ctx, `SELECT COALESCE(data->>'line','') FROM runtime.form_record WHERE id = $1::uuid`, id).Scan(&line); err == nil && line == "CL09" {
			entryOfCL09 = id
			break
		}
	}
	var requestedBefore, requestedAfter int64
	_ = d.pool.QueryRow(ctx, `SELECT requested FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, d.revID).Scan(&requestedBefore)
	st, raw = d.req("POST", "/api/records/delete", d.dev, map[string]any{"ids": []string{recs["CL05"], recs["CL07"], entryOfCL09}})
	if st != http.StatusOK {
		t.Fatalf("bulk delete: %d %s", st, raw)
	}
	var res struct{ Deleted int }
	_ = json.Unmarshal(raw, &res)
	if res.Deleted != 2+4+1 { // two lines, their four entries, and the entry
		t.Errorf("bulk delete deleted %d records, want 7", res.Deleted)
	}
	_ = d.pool.QueryRow(ctx, `SELECT requested FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, d.revID).Scan(&requestedAfter)
	if requestedAfter-requestedBefore != 1 {
		t.Errorf("the bulk delete asked for %d recalculations, want 1", requestedAfter-requestedBefore)
	}
	settled()
	same("CL05, CL07 and an entry of CL09 deleted together")
}
