package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// GET /api/metrics reads a dimensionless input the way the grid does: the
// latest typed value unless a table of records feeds the metric, plus every
// posting. It read the latest row whatever its source: one posting, or a
// typed value every other read had set aside.
func TestMetricsReaderAddsPostingsAndSetsTypedValuesAside(t *testing.T) {
	f := setupDevAuthoringFixture(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	read := func() float64 {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", f.srv.URL+"/api/metrics?revision_id="+f.revID, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", "dev-audit-pa")
		req.Header.Set("X-App-Id", f.appID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		var rows []struct {
			ID    string   `json:"id"`
			Value *float64 `json:"value"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/metrics: %d %v", resp.StatusCode, err)
		}
		for _, r := range rows {
			if r.ID == f.metricID {
				if r.Value == nil {
					return -1
				}
				return *r.Value
			}
		}
		t.Fatalf("GET /api/metrics lists no %s", f.metricID)
		return 0
	}

	// Typed twice: the latest counts.
	exec(`INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, entered_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, '{}', 4, now() - interval '1 hour'), ($1::uuid, $2::uuid, $3::uuid, '{}', 7, now())`,
		f.modelID, f.revID, f.metricID)
	if v := read(); v != 7 {
		t.Errorf("typed only: %v, want 7", v)
	}

	// A table feeds it: the typed value is set aside, and the postings add up.
	var mappingID string
	if err := f.pool.QueryRow(ctx, `INSERT INTO model.form_metric_mapping (model_id, revision_id, form_id, name, source_field, target_metric_id, dimension_mappings)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'post', 'amount', $4::uuid, '{}') RETURNING id::text`,
		f.modelID, f.revID, f.formID, f.metricID).Scan(&mappingID); err != nil {
		t.Fatal(err)
	}
	if v := read(); v != -1 && v != 0 {
		t.Errorf("fed, nothing posted yet: %v, want no value", v)
	}
	exec(`INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, source_ref, entered_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, '{}', 10, $4::uuid, now() - interval '1 minute')`, f.modelID, f.revID, f.metricID, mappingID)
	var otherMapping string
	if err := f.pool.QueryRow(ctx, `INSERT INTO model.form_metric_mapping (model_id, revision_id, form_id, name, source_field, target_metric_id, dimension_mappings)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'post 2', 'amount', $4::uuid, '{}') RETURNING id::text`,
		f.modelID, f.revID, f.formID, f.metricID).Scan(&otherMapping); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, source_ref)
		VALUES ($1::uuid, $2::uuid, $3::uuid, '{}', 5, $4::uuid)`, f.modelID, f.revID, f.metricID, otherMapping)
	if v := read(); v != 15 {
		t.Errorf("fed by two postings (10 and 5), typed 7 set aside: %v, want 15", v)
	}
}
