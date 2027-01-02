package gateway

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// A business admin copies the values typed into one member to another — the
// plan into the budget — in one step, each checked as a typed value is
// (owner request, 2026-11-07: the budget was frozen by downloading the plan
// and uploading it again).
func TestBusinessAdminCopiesValues(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	path := "/api/business-admin/copy-values"
	body := map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US"}

	if status, raw := d.req("POST", path, d.westRep, body); status != http.StatusForbidden {
		t.Errorf("business user: %d %s, want 403", status, raw)
	}
	if status, raw := d.req("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "UK"}); status != http.StatusBadRequest {
		t.Errorf("the same member: %d %s, want 400", status, raw)
	}
	if status, raw := d.req("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "AMER"}); status != http.StatusBadRequest {
		t.Errorf("a parent member: %d %s, want 400", status, raw)
	}

	dry := d.call("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US", "dry_run": true})
	if dry["cells"] != float64(4) || dry["dry_run"] != true {
		t.Fatalf("dry run: %v, want the UK's 4 values (units, revenue, cost, target)", dry)
	}
	latest := func(geo string) float64 {
		t.Helper()
		var v float64
		if err := d.pool.QueryRow(context.Background(), `
			SELECT value FROM runtime.fact_input
			WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND dim_members->>$3 = $4 AND dim_members->>$5 = 'LAPTOP'
			ORDER BY entered_at DESC LIMIT 1`, d.revID, d.metric["revenue"], d.geoDim, geo, d.prodDim).Scan(&v); err != nil {
			return -1
		}
		return v
	}
	if got := latest("US"); got != -1 {
		t.Fatalf("a dry run wrote US laptops: %v", got)
	}
	// A copy behaves as a batch of cells (owner, 2026-12-22): the grid's
	// grid_change rule fires for each metric whose values changed, and the
	// revision is marked as recalculating meanwhile.
	ctx := context.Background()
	var wfDef, rule string
	if err := d.pool.QueryRow(ctx, `
		INSERT INTO workflow.workflow_def (application_id, name, trigger_event, steps, status, published_at)
		VALUES ($1::uuid, 'Review copy', 'manual', $2::jsonb, 'published', now()) RETURNING id::text`, d.appID, wtStepsJSON).Scan(&wfDef); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(ctx, `
		INSERT INTO workflow.automation_rule (application_id, name, trigger_type, workflow_name, workflow_def_id, enabled, revision_id, source_grid_id)
		VALUES ($1::uuid, 'On Sales', 'grid_change', 'Review copy', $2::uuid, true, $3::uuid, $4::uuid) RETURNING id::text`,
		d.appID, wfDef, d.revID, d.gridID).Scan(&rule); err != nil {
		t.Fatal(err)
	}
	res := d.call("POST", path, d.admin, body)
	if res["cells"] != float64(4) || res["recalculating"] != true {
		t.Fatalf("copy: %v, want 4 cells, recalculating", res)
	}
	if got := latest("US"); got != 900_000 {
		t.Errorf("US laptop revenue after the copy = %v, want the UK's 900,000", got)
	}
	if got := latest("UK"); got != 900_000 {
		t.Errorf("the copy changed its source: UK = %v", got)
	}
	runs := func() int {
		var n int
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM workflow.execution WHERE rule_id=$1::uuid`, rule).Scan(&n)
		return n
	}
	deadline := time.Now().Add(10 * time.Second)
	for runs() < 4 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := runs(); got != 4 {
		t.Errorf("the grid_change rule ran %d time(s) after the copy, want 4 (one per metric changed)", got)
	}
}

// "only" narrows a copy to members of another dimension (a parent standing
// for its leaves): next year's months of the plan into the budget, not the
// approved year (2026-11-19). A value without that dimension is outside it.
func TestCopyValuesOnlyWhere(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	path := "/api/business-admin/copy-values"
	ctx := context.Background()
	var prod string
	var want float64
	if err := d.pool.QueryRow(ctx, `
		SELECT dim_members->>$3, count(DISTINCT (metric_id, dim_members))::float8 FROM runtime.fact_input
		WHERE revision_id = $1::uuid AND dim_members->>$2 = 'UK' AND dim_members ? $3 AND source_ref IS NULL
		GROUP BY 1 ORDER BY 2 DESC LIMIT 1`, d.revID, d.geoDim, d.prodDim).Scan(&prod, &want); err != nil {
		t.Fatal(err)
	}
	dry := d.call("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US", "dry_run": true,
		"only": map[string][]string{d.prodDim: {prod}}})
	if dry["cells"] != want {
		t.Errorf("only %s: %v cells, want the UK's %v values of it", prod, dry["cells"], want)
	}
	all := d.call("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US", "dry_run": true})
	if n, _ := all["cells"].(float64); n < want {
		t.Errorf("unnarrowed copy %v < narrowed %v", n, want)
	}
	if status, raw := d.req("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US",
		"only": map[string][]string{d.geoDim: {"UK"}}}); status != http.StatusBadRequest {
		t.Errorf("narrowing by the dimension copied along: %d %s, want 400", status, raw)
	}
	if status, raw := d.req("POST", path, d.admin, map[string]any{"dimension_id": d.geoDim, "from": "UK", "to": "US",
		"only": map[string][]string{d.prodDim: {"NO_SUCH"}}}); status != http.StatusBadRequest {
		t.Errorf("an unknown member: %d %s, want 400", status, raw)
	}
}
