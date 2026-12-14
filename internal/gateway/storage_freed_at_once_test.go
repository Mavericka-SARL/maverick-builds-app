package gateway

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Discarding an AI draft and a full-reload import give their space back at
// once, as the developer's deletes do: the tenant's storage is re-measured
// before the answer, not at the next usage sweep up to five minutes later
// (O145). Before, both left the figure — and a workspace read-only for its
// storage — as it was until the sweep.
func TestFreedSpaceShowsAtOnceAfterADraftDiscardOrAFullReload(t *testing.T) {
	f := newDedicatedFixture(t, Deps{Signup: SignupConfig{Playground: true}})
	id, workspace, tctx := f.tenantOn(t, "Reclaim Co", "enterprise")
	pool, err := f.router.Pool(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	devID := f.seed(t, tctx, "dev-o145", "dev@o145.test", "Dana", "developer", workspace)
	app := seedApp(t, tctx, pool, id, workspace)
	dev := call{persona: "dev-o145", tenant: id, app: app}
	q := func(sql string, args ...any) string {
		t.Helper()
		var out string
		if err := pool.QueryRow(tctx, sql, args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	model := q(`INSERT INTO core.model (application_id, name) VALUES ($1::uuid, 'Plan') RETURNING id::text`, app)
	rev := q(`INSERT INTO model.revision (model_id, name) VALUES ($1::uuid, 'Working') RETURNING id::text`, model)
	q(`UPDATE core.model SET active_revision_id = $2::uuid, active_revision_name = 'Working' WHERE id = $1::uuid RETURNING id::text`, model, rev)
	dim := q(`INSERT INTO model.dimension_def (model_id, revision_id, name, agg_rule) VALUES ($1::uuid, $2::uuid, 'Region', 'sum') RETURNING id::text`, model, rev)
	metric := q(`INSERT INTO model.metric_def (model_id, revision_id, name, is_input, agg_rule) VALUES ($1::uuid, $2::uuid, 'Revenue', true, 'sum') RETURNING id::text`, model, rev)
	if code, body := do(t, f.srv, dev, http.MethodPost, "/api/developer/dimensions/"+dim+"/members", map[string]any{"code": "DE", "label": "DE"}); code != http.StatusOK {
		t.Fatalf("member: %d %s", code, body)
	}
	code, body := do(t, f.srv, dev, http.MethodPost, "/api/developer/grids", map[string]any{"name": "Plan", "revision_id": rev})
	var created struct {
		ID string `json:"id"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &created) != nil || created.ID == "" {
		t.Fatalf("grid: %d %s", code, body)
	}
	grid := created.ID
	for _, p := range []string{"/dimensions/" + dim, "/metrics/" + metric} {
		if code, body := do(t, f.srv, dev, http.MethodPost, "/api/developer/grids/"+grid+p, nil); code != http.StatusOK {
			t.Fatalf("grid %s: %d %s", p, code, body)
		}
	}

	// 60,000 typed values the full reload will clear, and a draft holding
	// 60,000 calculated cells of its own.
	if _, err := pool.Exec(tctx, `INSERT INTO runtime.fact_input (model_id, revision_id, dim_members, metric_id, value)
		SELECT $1::uuid, $2::uuid, jsonb_build_object($3::text, 'R' || i), $4::uuid, i FROM generate_series(1, 60000) i`, model, rev, dim, metric); err != nil {
		t.Fatal(err)
	}
	draft := q(`INSERT INTO model.revision (model_id, name) VALUES ($1::uuid, 'AI draft') RETURNING id::text`, model)
	if _, err := pool.Exec(tctx, `INSERT INTO runtime.calc_result (model_id, revision_id, dim_members, metric_id, value)
		SELECT $1::uuid, $2::uuid, jsonb_build_object('i', i), $3::uuid, i FROM generate_series(1, 60000) i`, model, draft, metric); err != nil {
		t.Fatal(err)
	}
	session := q(`INSERT INTO ai_assistant.session (application_id, model_id, user_id, llm_provider, llm_model, draft_revision_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'openai', 'test', $4::uuid) RETURNING id::text`, app, model, devID, draft)
	analyze(t, tctx, pool)
	if _, err := f.plans.Sweep(tctx, pool, id); err != nil {
		t.Fatal(err)
	}
	start := f.listedTenant(t, id).Storage

	if code, body := do(t, f.srv, dev, http.MethodPost, "/api/ai/sessions/"+session+"/discard-draft", nil); code != http.StatusOK {
		t.Fatalf("discard: %d %s", code, body)
	}
	afterDiscard := f.listedTenant(t, id).Storage
	t.Logf("storage %d KB -> %d KB right after the draft was discarded", start>>10, afterDiscard>>10)
	if afterDiscard >= start-(1<<20) {
		t.Fatalf("discarding the draft left the storage at %d of %d bytes until the next sweep", afterDiscard, start)
	}

	if code, body := do(t, f.srv, dev, http.MethodPost, "/api/import/upload", map[string]string{
		"csv": "Region,Revenue\nDE,1\n", "revision_id": rev, "import_mode": "full_reload",
	}); code != http.StatusOK {
		t.Fatalf("full reload: %d %s", code, body)
	}
	afterReload := f.listedTenant(t, id).Storage
	t.Logf("storage %d KB -> %d KB right after the full reload", afterDiscard>>10, afterReload>>10)
	if afterReload >= afterDiscard-(1<<20) {
		t.Fatalf("the full reload left the storage at %d of %d bytes until the next sweep", afterReload, afterDiscard)
	}
}
