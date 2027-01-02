package gateway

import (
	"context"
	"io"
	"net/http"
	"testing"
)

// Workflow activity answers a grid read afresh only where it can change what
// the read shows, a cell's lock (migration 227, found
// 2026-12-23): a run with no member scope, and a scoped run's task, leave the
// poll at 304; a run scoped to members, and its approval opening, answer it
// anew.
func TestGridPollIgnoresWorkflowsThatLockNothing(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	ctx := context.Background()
	path := "/api/grid?revision_id=" + d.revID + "&grid_def_id=" + d.gridID
	get := func(tag string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", d.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", d.dev)
		req.Header.Set("X-App-Id", d.appID)
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, resp.Header.Get("ETag")
	}
	one := func(q string, args ...any) string {
		t.Helper()
		var id string
		if err := d.pool.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	steps := `[{"id":"review","type":"approval","name":"Review"},{"id":"enter","type":"task","name":"Enter corrections"}]`
	workflow := func(name, schema string) string {
		return one(`INSERT INTO workflow.workflow_def (application_id, revision_id, name, trigger_event, steps, context_schema, status, published_at)
			VALUES ($1::uuid, $2::uuid, $3, 'manual', $4::jsonb, $5::jsonb, 'published', now()) RETURNING id::text`, d.appID, d.revID, name, steps, schema)
	}
	run := func(def, context string) string {
		return one(`INSERT INTO workflow.workflow_instance (workflow_def_id, status, context) VALUES ($1::uuid, 'running', $2::jsonb) RETURNING id::text`, def, context)
	}
	step := func(runID, stepDef string) {
		t.Helper()
		if _, err := d.pool.Exec(ctx, `INSERT INTO workflow.workflow_step (instance_id, step_def_id, status) VALUES ($1::uuid, $2, 'in_progress')`, runID, stepDef); err != nil {
			t.Fatal(err)
		}
	}

	// The workflows are defined first: a definition is a change every read
	// answers for.
	review := workflow("Monthly review", "[]")
	signOff := workflow("UK sign-off", `[{"key":"region","data_type":"Dimension member","dimension_id":"`+d.geoDim+`"}]`)
	status, first := get("")
	if status != http.StatusOK || first == "" {
		t.Fatalf("first read: %d, tag %q", status, first)
	}
	// A review with no member scope locks nothing, even with its approval open.
	open := run(review, "{}")
	step(open, "review")
	if status, _ := get(first); status != http.StatusNotModified {
		t.Errorf("a run that locks nothing answered the poll anew: %d", status)
	}
	// A run scoped to the UK can lock the UK's cells: the read is answered anew.
	scoped := run(signOff, `{"region":"UK"}`)
	status, second := get(first)
	if status != http.StatusOK {
		t.Fatalf("a run scoped to members left the poll at %d", status)
	}
	// Its task changes no lock; its approval opening does.
	step(scoped, "enter")
	if status, _ := get(second); status != http.StatusNotModified {
		t.Errorf("a scoped run's task answered the poll anew: %d", status)
	}
	step(scoped, "review")
	if status, _ := get(second); status != http.StatusOK {
		t.Errorf("a scoped run's open approval left the poll at %d; its cells are locked now", status)
	}
}
