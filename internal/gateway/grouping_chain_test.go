package gateway

import (
	"context"
	"testing"
)

// A grouping of a grouping (outputs → objectives by objective → priorities
// by priority) relates to the dimension at its base: a metric on priorities
// reading one on outputs takes each priority's own outputs, a SUMIFS on
// outputs selects them by priority, a formula edit keeps them, and a change
// of an objective's priority regroups. Only a direct grouping related
// before: every priority read the total of all outputs, with no error
// (2026-12-12, from the CRU build's "value two groupings up").
func TestChainOfGroupingsReadsEachGroupsOwnMembers(t *testing.T) {
	f := setupDimFormulaFixture(t)
	dims := "/api/developer/dimensions"

	outputs := f.call("POST", dims, map[string]any{"name": "outputs", "revision_id": f.revID})
	f.call("POST", dims+"/"+outputs+"/properties", map[string]any{"name": "objective", "data_type": "text"})
	for code, objective := range map[string]string{"O1": "OB1", "O2": "OB1", "O3": "OB2", "O4": "OB2", "O5": "OB3"} {
		id := f.call("POST", dims+"/"+outputs+"/members", map[string]any{"code": code, "label": code})
		f.call("PATCH", dims+"/"+outputs+"/members/"+id, map[string]any{
			"code": code, "label": code, "properties": map[string]string{"objective": objective}})
	}
	objectives := f.call("POST", dims, map[string]any{"name": "objectives", "revision_id": f.revID,
		"source_dimension_id": outputs, "source_property": "objective", "derive_members": true})
	f.call("POST", dims+"/"+objectives+"/properties", map[string]any{"name": "priority", "data_type": "text"})
	objMember := map[string]string{}
	rows, err := f.pool.Query(context.Background(), `SELECT id::text, code FROM model.dimension_member WHERE dimension_id=$1::uuid`, objectives)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, code string
		_ = rows.Scan(&id, &code)
		objMember[code] = id
	}
	rows.Close()
	if len(objMember) != 3 {
		t.Fatalf("derived objectives %v, want OB1..OB3", objMember)
	}
	setPriority := func(code, priority string) {
		t.Helper()
		f.call("PATCH", dims+"/"+objectives+"/members/"+objMember[code], map[string]any{
			"code": code, "label": code, "properties": map[string]string{"priority": priority}})
	}
	for code, priority := range map[string]string{"OB1": "P1", "OB2": "P1", "OB3": "P2"} {
		setPriority(code, priority)
	}
	priorities := f.call("POST", dims, map[string]any{"name": "priorities", "revision_id": f.revID,
		"source_dimension_id": objectives, "source_property": "priority", "derive_members": true})

	one := f.call("POST", "/api/developer/metrics", f.metricBody("one", ""))
	byOutput := f.call("POST", "/api/developer/grids", map[string]any{"name": "Outputs", "revision_id": f.revID})
	f.call("POST", "/api/developer/grids/"+byOutput+"/dimensions/"+outputs, nil)
	f.call("POST", "/api/developer/grids/"+byOutput+"/metrics/"+one, nil)
	for _, code := range []string{"O1", "O2", "O3", "O4", "O5"} {
		f.call("POST", "/api/cells", map[string]any{"model_id": f.modelID, "metric_id": one, "revision_id": f.revID,
			"dim_codes": map[string]string{outputs: code}, "value": 1})
	}
	inP1 := f.call("POST", "/api/developer/metrics", f.metricBody("in_p1", `SUMIFS(one, priorities, "P1")`))
	f.call("POST", "/api/developer/grids/"+byOutput+"/metrics/"+inP1, nil)
	byPriority := f.call("POST", "/api/developer/grids", map[string]any{"name": "Priorities", "revision_id": f.revID})
	f.call("POST", "/api/developer/grids/"+byPriority+"/dimensions/"+priorities, nil)
	rsN := f.call("POST", "/api/developer/metrics", f.metricBody("rs_n", "one"))
	rsElig := f.call("POST", "/api/developer/metrics", f.metricBody("rs_elig", "one * 2"))
	f.call("POST", "/api/developer/grids/"+byPriority+"/metrics/"+rsN, nil)
	f.call("POST", "/api/developer/grids/"+byPriority+"/metrics/"+rsElig, nil)

	f.awaitCalc(rsN, map[string]string{priorities: "P1"}, 4)
	f.awaitCalc(rsN, map[string]string{priorities: "P2"}, 1)
	f.awaitCalc(rsElig, map[string]string{priorities: "P1"}, 8)
	f.awaitCalc(inP1, map[string]string{outputs: "O5"}, 4)

	// The edit: each priority still reads its own outputs.
	f.call("PATCH", "/api/developer/metrics/"+rsN, map[string]any{"formula": "one * 10"})
	f.awaitCalc(rsN, map[string]string{priorities: "P1"}, 40)
	f.awaitCalc(rsN, map[string]string{priorities: "P2"}, 10)
	f.awaitCalc(rsElig, map[string]string{priorities: "P2"}, 2)
	cells := f.gridCells(byPriority)
	if !nearly(cells[rsN+":P1"], 40) || !nearly(cells[rsN+":P2"], 10) {
		t.Errorf("grid by priority after the edit: P1 %v, P2 %v; want 40 and 10 (cells %v)", cells[rsN+":P1"], cells[rsN+":P2"], cells)
	}

	// OB2 moves to P2: the middle of the chain regroups its outputs.
	setPriority("OB2", "P2")
	f.awaitCalc(rsN, map[string]string{priorities: "P1"}, 20)
	f.awaitCalc(rsN, map[string]string{priorities: "P2"}, 30)
	f.awaitCalc(inP1, map[string]string{outputs: "O5"}, 2)
}
