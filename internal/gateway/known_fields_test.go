package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A developer's write refuses a field it does not take, naming it
// (found 2026-12-22): "parent_code" for "parent_member_id"
// made a member without its parent and answered 201.
func TestDeveloperWritesRefuseUnknownFields(t *testing.T) {
	d := setupSalesDemo(t)
	members := "/api/developer/dimensions/" + d.geoDim + "/members?revision_id=" + d.revID

	status, body := d.req("POST", members, d.dev, map[string]any{"code": "FR", "label": "France", "parent_code": "EMEA"})
	if status != http.StatusBadRequest || !strings.Contains(string(body), `parent_code`) {
		t.Fatalf("a misspelt field: %d %s, want 400 naming parent_code", status, body)
	}
	var made int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM model.dimension_member
		WHERE dimension_id = $1::uuid AND code = 'FR'`, d.geoDim).Scan(&made); err != nil || made != 0 {
		t.Fatalf("the refused member was made (%d, %v)", made, err)
	}
	if status, body := d.req("POST", members, d.dev, map[string]any{"code": "FR", "label": "France", "parent_member_id": d.geo["EMEA"]}); status >= 300 {
		t.Fatalf("the right field: %d %s", status, body)
	}
	var parent string
	if err := d.pool.QueryRow(context.Background(), `SELECT coalesce(p.code, '') FROM model.dimension_member m
		LEFT JOIN model.dimension_member p ON p.id = m.parent_member_id
		WHERE m.dimension_id = $1::uuid AND m.code = 'FR'`, d.geoDim).Scan(&parent); err != nil || parent != "EMEA" {
		t.Errorf("France's parent: %q (%v), want EMEA", parent, err)
	}

	// A rule made switched off is off ("enabled" was dropped, and it ran).
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Planners"})["id"].(string)
	status, body = d.req("POST", "/api/automation/rules", d.dev, map[string]any{"name": "Watch, off", "trigger_type": "grid_change",
		"source_grid_id": d.gridID, "action": "advisor", "enabled": false,
		"advisor": map[string]any{"role_ids": []string{role}, "brief": "Look for what moved.", "notify": false, "research": false}})
	if status != http.StatusOK {
		t.Fatalf("a rule made switched off: %d %s", status, body)
	}
	var rule map[string]any
	_ = json.Unmarshal(body, &rule)
	off := idOf(rule)
	var enabled bool
	if err := d.pool.QueryRow(context.Background(), `SELECT enabled FROM workflow.automation_rule WHERE id = $1::uuid`, off).Scan(&enabled); err != nil || enabled {
		t.Errorf("a rule made with enabled false: enabled %v (%v)", enabled, err)
	}

	// A metric's settings, the same.
	if status, body := d.req("PATCH", "/api/developer/metrics/"+d.metric["units"], d.dev, map[string]any{"blank_as_zeros": true}); status != http.StatusBadRequest ||
		!strings.Contains(string(body), "blank_as_zeros") {
		t.Errorf("a misspelt metric setting: %d %s, want 400 naming it", status, body)
	}

	// A body a route may go without (a workflow's check of its stored
	// definition) still may; a field it does not take is refused.
	var wf string
	if err := d.pool.QueryRow(context.Background(), `INSERT INTO workflow.workflow_def (application_id, revision_id, name, trigger_event, steps, status)
		VALUES ($1::uuid, $2::uuid, 'Check', 'manual', '[]'::jsonb, 'draft') RETURNING id::text`, d.appID, d.revID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if status, body := d.req("POST", "/api/developer/workflows/"+wf+"/validate", d.dev, nil); status != http.StatusOK {
		t.Errorf("validating the stored definition: %d %s", status, body)
	}
	if status, body := d.req("POST", "/api/developer/workflows/"+wf+"/validate", d.dev, map[string]any{"stepz": []any{}}); status != http.StatusBadRequest ||
		!strings.Contains(string(body), "stepz") {
		t.Errorf("a draft with a misspelt field: %d %s, want 400 naming it", status, body)
	}
}
