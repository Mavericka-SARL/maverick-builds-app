package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A table naming who changes each record (migration 200): to a holder of
// one of its roles, the members whose record names someone else in the
// person field are read-only — their records and their cells — while every
// member stays visible; a person outside the roles keeps the access they
// had; clearing the setting gives today's behaviour back.
func TestPersonFieldNamesWhoChangesEachRecord(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()
	projDim := idOf(d.call("POST", "/api/developer/dimensions", d.dev, map[string]any{"name": "project", "revision_id": d.revID}))
	table := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{
		"name": "projects", "label": "Projects", "edit_access": "everyone",
		"fields": []map[string]any{
			{"name": "code", "label": "Project ID", "type": "text", "code": true, "core": true},
			{"name": "name", "label": "Project", "type": "text", "required": true},
			{"name": "manager", "label": "Project manager", "type": "person"},
		},
		"keeps_dimension_id": projDim, "member_label_field": "name",
	}))
	p1 := idOf(d.call("POST", "/api/forms/"+table+"/records", d.dev, map[string]any{"data": map[string]any{"code": "P1", "name": "West clinic", "manager": d.westRepID}}))
	p2 := idOf(d.call("POST", "/api/forms/"+table+"/records", d.dev, map[string]any{"data": map[string]any{"code": "P2", "name": "East school", "manager": d.eastRepID}}))
	var roleID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.business_role (workspace_id, name) VALUES ($1::uuid, 'Project Manager') RETURNING id::text`, d.wsID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{d.westRepID, d.eastRepID} {
		if _, err := d.pool.Exec(ctx, `INSERT INTO identity.business_role_member (role_id, user_id) VALUES ($1::uuid, $2::uuid)`, roleID, u); err != nil {
			t.Fatal(err)
		}
	}
	// A cell input on the projects.
	grid := idOf(d.call("POST", "/api/developer/grids", d.dev, map[string]any{"name": "Project budget", "revision_id": d.revID}))
	d.call("POST", "/api/developer/grids/"+grid+"/dimensions/"+projDim, d.dev, nil)
	budget := idOf(d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "proj_budget", "label": "Budget", "is_input": true,
		"revision_id": d.revID, "format": "number", "agg_rule": "sum"}))
	d.call("POST", "/api/developer/grids/"+grid+"/metrics/"+budget, d.dev, nil)
	writeBudget := func(persona, code string, v float64) int {
		st, _ := d.req("POST", "/api/cells", persona, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "metric_id": budget,
			"dim_codes": map[string]string{projDim: code}, "value": v})
		return st
	}
	rename := func(persona, rec, code, name, manager string) int {
		st, _ := d.req("PUT", "/api/records/"+rec, persona, map[string]any{"data": map[string]any{"code": code, "name": name, "manager": manager}})
		return st
	}

	// Refused settings: no person field, no roles, a role that is not there.
	for _, c := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"editor_field": "name", "editor_roles": []string{"Project Manager"}}, "is no person field of Projects"},
		{map[string]any{"editor_field": "manager", "editor_roles": []string{}}, "name the business roles"},
		{map[string]any{"editor_field": "manager", "editor_roles": []string{"Project Lead"}}, "no business role here"},
	} {
		if st, raw := d.req("PATCH", "/api/forms/"+table, d.dev, c.body); st != http.StatusBadRequest || !strings.Contains(string(raw), c.want) {
			t.Errorf("settings %v: %d %s, want 400 saying %q", c.body, st, raw, c.want)
		}
	}
	if st, raw := d.req("PATCH", "/api/forms/"+table, d.dev, map[string]any{"editor_field": "manager", "editor_roles": []string{"Project Manager"}}); st != http.StatusOK {
		t.Fatalf("set the editor field: %d %s", st, raw)
	}

	if st := rename(d.westRep, p1, "P1", "West clinic (phase 2)", d.westRepID); st != http.StatusOK {
		t.Errorf("the west rep renames the project naming them: %d, want 200", st)
	}
	if st := rename(d.westRep, p2, "P2", "East school (taken)", d.eastRepID); st != http.StatusForbidden {
		t.Errorf("the west rep renames the east rep's project: %d, want 403", st)
	}
	if st := writeBudget(d.westRep, "P1", 100); st != http.StatusOK {
		t.Errorf("the west rep budgets their project: %d, want 200", st)
	}
	if st := writeBudget(d.westRep, "P2", 100); st == http.StatusOK {
		t.Errorf("the west rep budgets the east rep's project: %d, want a refusal", st)
	}
	if st := writeBudget(d.eastRep, "P2", 50); st != http.StatusOK {
		t.Errorf("the east rep budgets their project: %d, want 200", st)
	}
	// Both projects stay visible to the west rep.
	g := d.call("GET", "/api/grid?revision_id="+d.revID+"&grid_def_id="+grid, d.westRep, nil)
	seen := map[string]bool{}
	for _, dim := range g["dimensions"].([]any) {
		for _, m := range dim.(map[string]any)["members"].([]any) {
			seen[m.(map[string]any)["code"].(string)] = true
		}
	}
	if !seen["P1"] || !seen["P2"] {
		t.Errorf("the west rep sees %v, want both projects", seen)
	}
	// Someone outside the role keeps the access they had.
	if st := rename(d.dev, p2, "P2", "East school", d.eastRepID); st != http.StatusOK {
		t.Errorf("the developer renames the east rep's project: %d, want 200", st)
	}
	// Handing the project over hands its editing over.
	if st := rename(d.dev, p2, "P2", "East school", d.westRepID); st != http.StatusOK {
		t.Fatalf("hand P2 to the west rep: %d", st)
	}
	if st := writeBudget(d.westRep, "P2", 70); st != http.StatusOK {
		t.Errorf("the west rep budgets the project handed to them: %d, want 200", st)
	}
	// In a tenant-level application (no workspace of its own) the role counts
	// from any workspace of its tenant, as a workflow step's roles do.
	if _, err := d.pool.Exec(ctx, `UPDATE core.application SET workspace_id = NULL WHERE id = $1::uuid`, d.appID); err != nil {
		t.Fatal(err)
	}
	if st := rename(d.eastRep, p1, "P1", "West clinic (east's now?)", d.westRepID); st != http.StatusForbidden {
		t.Errorf("tenant-level application: the east rep renames the west rep's project: %d, want 403", st)
	}
	// Cleared, everyone in the role edits every project again.
	if st, raw := d.req("PATCH", "/api/forms/"+table, d.dev, map[string]any{"editor_field": ""}); st != http.StatusOK {
		t.Fatalf("clear the editor field: %d %s", st, raw)
	}
	if st := rename(d.eastRep, p1, "P1", "West clinic", d.westRepID); st != http.StatusOK {
		t.Errorf("after clearing, the east rep renames the west rep's project: %d, want 200", st)
	}
}

// Who changes each record, two groupings above the cells: divisions group
// teams, teams group outputs, and a division's record names its director.
// A division manager could write another division's outputs — one cell or a
// batch — while that division's record was read-only to them (CRU
// work-planning build, 2026-12-01): the read-only scope stopped at the teams.
func TestPersonFieldReachesThroughAChainOfGroupings(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()
	dims := "/api/developer/dimensions"
	output := idOf(d.call("POST", dims, d.dev, map[string]any{"name": "output", "revision_id": d.revID}))
	d.call("POST", dims+"/"+output+"/properties", d.dev, map[string]any{"name": "team", "data_type": "text"})
	for code, team := range map[string]string{"O1": "T1", "O2": "T2", "O3": "T3"} {
		m := idOf(d.call("POST", dims+"/"+output+"/members", d.dev, map[string]any{"code": code, "label": code}))
		d.call("PATCH", dims+"/"+output+"/members/"+m, d.dev, map[string]any{"code": code, "label": code, "properties": map[string]string{"team": team}})
	}
	team := idOf(d.call("POST", dims, d.dev, map[string]any{"name": "team", "revision_id": d.revID,
		"source_dimension_id": output, "source_property": "team"}))
	d.call("POST", dims+"/"+team+"/properties", d.dev, map[string]any{"name": "division", "data_type": "text"})
	for code, division := range map[string]string{"T1": "CPP", "T2": "CPP", "T3": "OPS"} {
		m := idOf(d.call("POST", dims+"/"+team+"/members", d.dev, map[string]any{"code": code, "label": code}))
		d.call("PATCH", dims+"/"+team+"/members/"+m, d.dev, map[string]any{"code": code, "label": code, "properties": map[string]string{"division": division}})
	}
	divDim := idOf(d.call("POST", dims, d.dev, map[string]any{"name": "division", "revision_id": d.revID,
		"source_dimension_id": team, "source_property": "division"}))
	table := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{
		"name": "divisions", "label": "Divisions", "edit_access": "everyone",
		"fields": []map[string]any{
			{"name": "code", "label": "Division ID", "type": "text", "code": true, "core": true},
			{"name": "name", "label": "Division", "type": "text", "required": true},
			{"name": "director", "label": "Director", "type": "person"},
		},
		"keeps_dimension_id": divDim, "member_label_field": "name",
	}))
	d.call("POST", "/api/forms/"+table+"/records", d.dev, map[string]any{"data": map[string]any{"code": "CPP", "name": "Programmes", "director": d.westRepID}})
	d.call("POST", "/api/forms/"+table+"/records", d.dev, map[string]any{"data": map[string]any{"code": "OPS", "name": "Operations", "director": d.eastRepID}})
	var roleID string
	if err := d.pool.QueryRow(ctx, `INSERT INTO identity.business_role (workspace_id, name) VALUES ($1::uuid, 'Division Manager') RETURNING id::text`, d.wsID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO identity.business_role_member (role_id, user_id) VALUES ($1::uuid, $2::uuid)`, roleID, d.westRepID); err != nil {
		t.Fatal(err)
	}
	if st, raw := d.req("PATCH", "/api/forms/"+table, d.dev, map[string]any{"editor_field": "director", "editor_roles": []string{"Division Manager"}}); st != http.StatusOK {
		t.Fatalf("set the editor field: %d %s", st, raw)
	}
	effort := idOf(d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "o_effort", "label": "Effort", "is_input": true,
		"revision_id": d.revID, "format": "number", "agg_rule": "sum"}))
	grid := idOf(d.call("POST", "/api/developer/grids", d.dev, map[string]any{"name": "Output effort", "revision_id": d.revID}))
	d.call("POST", "/api/developer/grids/"+grid+"/dimensions/"+output, d.dev, nil)
	d.call("POST", "/api/developer/grids/"+grid+"/metrics/"+effort, d.dev, nil)
	write := func(code string) int {
		st, _ := d.req("POST", "/api/cells", d.westRep, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "metric_id": effort,
			"dim_codes": map[string]string{output: code}, "value": 5})
		return st
	}
	if st := write("O1"); st != http.StatusOK {
		t.Errorf("the CPP director writes a CPP output: %d, want 200", st)
	}
	if st := write("O3"); st == http.StatusOK {
		t.Errorf("the CPP director writes an OPS output: %d, want a refusal", st)
	}
	st, raw := d.req("POST", "/api/cells/batch", d.westRep, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "cells": []map[string]any{
		{"metric_id": effort, "dim_codes": map[string]string{output: "O2"}, "value": 1},
		{"metric_id": effort, "dim_codes": map[string]string{output: "O3"}, "value": 1},
	}})
	if st == http.StatusOK && !strings.Contains(string(raw), "read-only") {
		t.Errorf("a batch with an OPS output from the CPP director: %d %s, want O3 refused", st, raw)
	}
	var stored int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.fact_input WHERE metric_id = $1::uuid AND dim_members->>$2 = 'O3'`, effort, output).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("O3 has %d stored values (%v), want none", stored, err)
	}
}
