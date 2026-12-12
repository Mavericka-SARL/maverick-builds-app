package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestRecordsDeletedTogetherCheckEachPosting: a delete of several records
// that post checks each record's cell for its creator, as a delete of one
// does — the request's checks read the table, the access rules and the
// definitions once (recordpost.PostingChecks), and a record in a cell its
// creator may only read is still refused. Deleting the others withdraws
// their postings.
func TestRecordsDeletedTogetherCheckEachPosting(t *testing.T) {
	f := setupRollupFixture(t)
	ctx := context.Background()
	q := func(sql string, args ...any) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("query %q: %v", sql, err)
		}
		return id
	}
	formID := q(`
		INSERT INTO model.form_def (model_id, revision_id, name, label, fields)
		VALUES ($1::uuid, $2::uuid, 'dp_reports', 'Reports',
			jsonb_build_array(
				jsonb_build_object('name','amount','label','Amount','type','number'),
				jsonb_build_object('name','staff_code','label','Staff','type','text'),
				jsonb_build_object('name','status','label','Status','type','status')
			))
		RETURNING id::text`, f.modelID, f.workingRevID)
	mappingID := q(`
		INSERT INTO model.form_metric_mapping
		  (model_id, revision_id, form_id, grid_id, name, source_field, target_metric_id,
		   aggregation, posting_statuses, dimension_mappings, live_posting)
		VALUES ($1::uuid, $2::uuid, $3::uuid, NULL, 'reports mapping', 'amount', $4::uuid,
		        'sum', ARRAY['submitted'], $5::jsonb, true)
		RETURNING id::text`, f.modelID, f.workingRevID, formID, f.amountMetricID, fmt.Sprintf(`{"%s":"staff_code"}`, f.staffDimID))

	const persona = "rollup-test-manager"
	submit := func(staff string, amount float64) string {
		t.Helper()
		st, body := f.do(t, "POST", "/api/forms/"+formID+"/records", persona, map[string]any{
			"data": map[string]any{"amount": amount, "staff_code": staff},
		})
		id, _ := body["id"].(string)
		if st != http.StatusOK || id == "" {
			t.Fatalf("create a report on %s: %d %v", staff, st, body)
		}
		if st, body = f.do(t, "PUT", "/api/records/"+id, persona, map[string]any{
			"data": map[string]any{"amount": amount, "staff_code": staff}, "status": "submitted",
		}); st != http.StatusOK {
			t.Fatalf("submit the report on %s: %d %v", staff, st, body)
		}
		return id
	}
	r1, r2, r3 := submit("STAFF_A1", 10), submit("STAFF_A2", 20), submit("STAFF_A2", 30)
	postings := func() int {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.form_record_posting WHERE mapping_id=$1::uuid`, mappingID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Postings land after the save.
	waitPostings := func(want int, what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for postings() != want {
			if time.Now().After(deadline) {
				t.Fatalf("postings %s: %d, want %d", what, postings(), want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitPostings(3, "after three submissions")

	// STAFF_A1 becomes read-only for the reports' creator.
	if _, err := f.pool.Exec(ctx, `INSERT INTO identity.user_access_rule (user_id, rule_type, ref_id, access)
		VALUES ($1::uuid, 'dimension_member', $2, 'read')`, f.managerID, f.staffA1ID); err != nil {
		t.Fatal(err)
	}

	for _, dry := range []bool{true, false} {
		st, body := f.do(t, "POST", "/api/records/delete", persona, map[string]any{"ids": []string{r2, r1, r3}, "dry_run": dry})
		if st != http.StatusConflict {
			t.Fatalf("delete (dry_run %v) with the read-only report: %d %v, want 409", dry, st, body)
		}
		refusals, _ := body["refusals"].([]any)
		if len(refusals) != 1 {
			t.Fatalf("refusals: %v, want the STAFF_A1 report's only", refusals)
		}
		r, _ := refusals[0].(map[string]any)
		if r["id"] != r1 || !strings.Contains(fmt.Sprint(r["error"]), "read-only for you") {
			t.Errorf("refusal %v: want %s, refused for its cell", r, r1)
		}
	}
	if n := postings(); n != 3 {
		t.Fatalf("postings after the refused deletes: %d, want 3", n)
	}

	if st, body := f.do(t, "POST", "/api/records/delete", persona, map[string]any{"ids": []string{r2, r3}}); st != http.StatusOK || body["deleted"] != float64(2) {
		t.Fatalf("delete the two others: %d %v, want 2 deleted", st, body)
	}
	waitPostings(1, "after deleting two reports")
}
