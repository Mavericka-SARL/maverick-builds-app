package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Clearing a dimension's parent dimension takes along its members' parents
// in that dimension (O078): a City under a Region member is at the top of
// City once City no longer declares Region, and the answer says how many.
func TestClearingAParentDimensionClearsMembersParents(t *testing.T) {
	f := setupRoundTripFixture(t)
	dev := "rollup-test-approver"
	call := func(method, path string, body any) (int, string) {
		t.Helper()
		return doAs(t, f.rollupFixture, method, path, dev, f.appID, body)
	}
	must := func(method, path string, body any) string {
		t.Helper()
		status, raw := call(method, path, body)
		if status != http.StatusOK && status != http.StatusCreated {
			t.Fatalf("%s %s: %d %s", method, path, status, raw)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(raw), &out)
		return out.ID
	}
	region := must("POST", "/api/developer/dimensions", map[string]any{"name": "o078_region", "revision_id": f.workingRevID})
	north := must("POST", "/api/developer/dimensions/"+region+"/members", map[string]any{"code": "NORTH", "label": "North"})
	city := must("POST", "/api/developer/dimensions", map[string]any{"name": "o078_city", "revision_id": f.workingRevID, "parent_dimension_id": region})
	oslo := must("POST", "/api/developer/dimensions/"+city+"/members", map[string]any{"code": "OSLO", "label": "Oslo", "parent_member_id": north})

	status, raw := call("PATCH", "/api/developer/dimensions/"+city, map[string]any{"parent_dimension_id": nil})
	if status != http.StatusOK || !strings.Contains(raw, `"cleared_member_parents":1`) {
		t.Fatalf("clearing the parent dimension: %d %s, want 200 saying 1 member's parent was cleared", status, raw)
	}
	parent := func(member string) string {
		var p *string
		if err := f.pool.QueryRow(context.Background(), `SELECT parent_member_id::text FROM model.dimension_member WHERE id = $1::uuid`, member).Scan(&p); err != nil {
			t.Fatal(err)
		}
		if p == nil {
			return ""
		}
		return *p
	}
	if p := parent(oslo); p != "" {
		t.Errorf("Oslo still has its parent %s in the former parent dimension", p)
	}
}
