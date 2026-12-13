package aiassistant_test

import (
	"context"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
)

// The AI Developer's switch of an input to calculated is one change with
// the metric's update, as the console's save is: the cell history names why
// the values went, and a step that fails after the switch — a name already
// taken — leaves the metric an input with its values. It ran on the pool
// step by step, so the reason was lost and a failure left the values
// dropped with the metric unchanged (2026-10-26).
func TestAIMetricKindSwitchIsOneChange(t *testing.T) {
	ctx := context.Background()
	pool := setupWriteExecutorDB(t)
	modelID := seedModel(t, pool)
	revID := seedRevision(t, pool, modelID, "Rev A")
	exec := aiassistant.NewWriteExecutor(pool, modelID, revID)
	run := func(tool string, params map[string]any) (string, error) {
		t.Helper()
		_, id, err := exec.Execute(ctx, tool, mustJSON(t, params))
		return id, err
	}
	withValue := func(name string) string {
		t.Helper()
		id, err := run("create_metric", map[string]any{"name": name, "is_input": true})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value)
			VALUES ($1::uuid, $2::uuid, $3::uuid, '{}', 5)`, modelID, revID, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	state := func(id string) (isInput bool, values int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT is_input, (SELECT count(*) FROM runtime.fact_input WHERE metric_id = $1::uuid)
			FROM model.metric_def WHERE id = $1::uuid`, id).Scan(&isInput, &values); err != nil {
			t.Fatal(err)
		}
		return
	}

	cost := withValue("cost")
	if _, err := run("update_metric", map[string]any{"metric_id": cost, "is_input": false, "formula": "1", "drop_values": true}); err != nil {
		t.Fatalf("switch cost to calculated: %v", err)
	}
	var reason string
	if err := pool.QueryRow(ctx, `SELECT delete_reason FROM runtime.fact_input_history WHERE metric_id = $1::uuid`, cost).Scan(&reason); err != nil {
		t.Fatalf("cost's dropped value in the history: %v", err)
	}
	if reason != "metric_became_calculated" {
		t.Errorf("history reason %q, want metric_became_calculated", reason)
	}

	price := withValue("price")
	if _, err := run("update_metric", map[string]any{"metric_id": price, "name": "cost", "is_input": false, "formula": "2", "drop_values": true}); err == nil {
		t.Fatal("renaming price to cost, a name taken, was not refused")
	}
	if isInput, values := state(price); !isInput || values != 1 {
		t.Errorf("after the refused step price is input=%v with %d value(s); want an input with its value", isInput, values)
	}

	// An input becoming text takes its values with it as notes, as the
	// console's save does.
	units := withValue("units")
	if _, err := run("update_metric", map[string]any{"metric_id": units, "format": "text"}); err != nil {
		t.Fatalf("switch units to text: %v", err)
	}
	var note string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(text_value, '') FROM runtime.fact_input WHERE metric_id = $1::uuid
		ORDER BY entered_at DESC, id DESC LIMIT 1`, units).Scan(&note); err != nil || note != "5" {
		t.Errorf("units' note after the switch to text = %q (%v), want 5", note, err)
	}
}
