package recordpost_test

import (
	"context"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/importpkg"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// statusFixture adds to the spend table a Status dimension (ON_TRACK,
// DELAYED), a dimension field dstatus of it, and a pick-list input metric
// u_status of it on the spend grid.
func statusFixture(t *testing.T, f *importFixture) (revID, gridID, statusDim, picklistID string) {
	t.Helper()
	ctx := context.Background()
	q := func(sql string, args ...any) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
		return id
	}
	revID = q(`SELECT revision_id::text FROM model.form_def WHERE id=$1::uuid`, f.form.ID)
	gridID = q(`SELECT grid_id::text FROM model.grid_metric WHERE metric_id=$1::uuid`, f.metricID)
	statusDim = q(`INSERT INTO model.dimension_def (model_id, revision_id, name, dimension_type) VALUES ($1::uuid,$2::uuid,'status','standard') RETURNING id::text`,
		f.form.ModelID, revID)
	q(`INSERT INTO model.dimension_member (dimension_id, code, label) VALUES ($1::uuid,'ON_TRACK','On track') RETURNING id::text`, statusDim)
	q(`INSERT INTO model.dimension_member (dimension_id, code, label) VALUES ($1::uuid,'DELAYED','Delayed') RETURNING id::text`, statusDim)
	picklistID = q(`INSERT INTO model.metric_def (model_id, revision_id, name, is_input, agg_rule, format, picklist_dimension_id)
		VALUES ($1::uuid,$2::uuid,'u_status',true,'none','picklist',$3::uuid) RETURNING id::text`, f.form.ModelID, revID, statusDim)
	q(`INSERT INTO model.grid_metric (grid_id, metric_id) VALUES ($1::uuid,$2::uuid) RETURNING grid_id::text`, gridID, picklistID)
	if _, err := f.pool.Exec(ctx, `UPDATE model.form_def SET fields = fields || jsonb_build_array(
		jsonb_build_object('name','dstatus','label','Delivery status','type','dimension','dimension_id',$2::text)) WHERE id = $1::uuid`,
		f.form.ID, statusDim); err != nil {
		t.Fatal(err)
	}
	form, err := crudapp.NewStore(f.pool).GetForm(ctx, f.form.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.form = form
	return revID, gridID, statusDim, picklistID
}

func statusRows(cells ...[3]string) []importpkg.RawRow {
	rows := make([]importpkg.RawRow, len(cells))
	for i, c := range cells {
		rows[i] = importpkg.RawRow{RowNumber: i + 2, Cells: map[string]string{"region": c[0], "amount": c[1], "dstatus": c[2]}}
	}
	return rows
}

// A record's dimension field posts its member into a pick-list metric of
// that dimension, the latest record's in each cell: an update's delivery
// status reaches a formula, a count by status and a chart. Before
// 2026-12-12 such a mapping was accepted and every record posted nothing.
// A field that names no member of the pick-list's dimension is refused when
// the mapping is saved.
func TestDimensionFieldPostsItsMemberIntoAPicklist(t *testing.T) {
	f := setupImport(t)
	ctx := context.Background()
	revID, gridID, statusDim, picklistID := statusFixture(t, &f)

	refs := crudapp.MappingRefs{FormID: f.form.ID, TargetMetricID: picklistID, SourceField: "dstatus",
		DimensionMappings: map[string]string{f.regionDim: "region"}}
	if refs.Aggregation = crudapp.MappingAggregation(ctx, f.pool, picklistID, "sum"); refs.Aggregation != "last" {
		t.Errorf("a new mapping into a pick-list stores %q, want last", refs.Aggregation)
	}
	if err := crudapp.CheckMappingRefs(ctx, f.pool, f.form.ModelID, revID, refs); err != nil {
		t.Fatalf("the pick-list's own dimension field: %v", err)
	}
	for _, bad := range []struct{ field, agg, says string }{
		{"amount", "last", "no field of the pick-list's dimension"},
		{"code", "last", "no field of the pick-list's dimension"},
		{"region", "last", "no field of the pick-list's dimension"}, // a dimension field of another dimension
		{"dstatus", "max", "takes the latest record's member"},
		{"dstatus", "count", "takes the latest record's member"},
	} {
		r := refs
		r.SourceField, r.Aggregation = bad.field, bad.agg
		if err := crudapp.CheckMappingRefs(ctx, f.pool, f.form.ModelID, revID, r); !crudapp.IsMappingRefError(err) || !strings.Contains(err.Error(), bad.says) {
			t.Errorf("%s (%s) into a pick-list: %v, want a refusal saying %q", bad.field, bad.agg, err, bad.says)
		}
	}

	var mappingID string
	if err := f.pool.QueryRow(ctx, `INSERT INTO model.form_metric_mapping (model_id, revision_id, form_id, grid_id, name, source_field,
		target_metric_id, aggregation, dimension_mappings)
		VALUES ($1::uuid,$2::uuid,$3::uuid,$4::uuid,'status','dstatus',$5::uuid,'last',jsonb_build_object($6::text,'region')) RETURNING id::text`,
		f.form.ModelID, revID, f.form.ID, gridID, picklistID, f.regionDim).Scan(&mappingID); err != nil {
		t.Fatal(err)
	}
	ps := recordpost.OnPool(f.pool, logger.New("test"))
	imp := func(cells ...[3]string) {
		t.Helper()
		if _, err := ps.Import(ctx, recordpost.ImportRequest{Form: f.form, CreatorID: f.userID,
			Header: []string{"region", "amount", "dstatus"}, Rows: statusRows(cells...), Inline: true}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(region string) string {
		t.Helper()
		var key float64
		_ = f.pool.QueryRow(ctx, `SELECT value FROM runtime.fact_input WHERE metric_id=$1::uuid AND dim_members->>$2 = $3`,
			picklistID, f.regionDim, region).Scan(&key)
		for _, code := range []string{"ON_TRACK", "DELAYED"} {
			if formula.PicklistKey(code) == key {
				return code
			}
		}
		if key == 0 {
			return ""
		}
		return "?"
	}
	imp([3]string{"EU", "10", "ON_TRACK"}, [3]string{"US", "20", "DELAYED"})
	if eu, us := status("EU"), status("US"); eu != "ON_TRACK" || us != "DELAYED" {
		t.Errorf("status by region: EU %q, US %q; want ON_TRACK and DELAYED", eu, us)
	}
	// A later record of EU wins there, and US keeps its own latest though
	// the newest record of the table is EU's.
	imp([3]string{"EU", "5", "DELAYED"})
	if eu, us := status("EU"), status("US"); eu != "DELAYED" || us != "DELAYED" {
		t.Errorf("after a later EU record: EU %q, US %q; want DELAYED and DELAYED", eu, us)
	}
	if eu := f.spend(t, "EU"); eu != 15 {
		t.Errorf("the spend posting beside it: EU %v, want 15", eu)
	}
	_ = statusDim
}

// "last" takes each cell's latest record, a Sync after it too. It took the
// mapping's latest: a cell whose latest record came before another cell's
// took the SUM of its postings; and a Sync posted every record anew at one
// moment, so each cell took its greatest value (2026-12-12).
func TestLastTakesEachCellsLatestRecord(t *testing.T) {
	f := setupImport(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE model.form_metric_mapping SET aggregation='last' WHERE id=$1::uuid`, f.mapping); err != nil {
		t.Fatal(err)
	}
	ps := recordpost.OnPool(f.pool, logger.New("test"))
	for _, rows := range [][]importpkg.RawRow{
		{{RowNumber: 2, Cells: map[string]string{"region": "EU", "amount": "30"}}},
		{{RowNumber: 2, Cells: map[string]string{"region": "EU", "amount": "10"}}},
		{{RowNumber: 2, Cells: map[string]string{"region": "US", "amount": "5"}}},
	} {
		if _, err := ps.Import(ctx, recordpost.ImportRequest{Form: f.form, CreatorID: f.userID,
			Header: []string{"region", "amount"}, Rows: rows, Inline: true}); err != nil {
			t.Fatal(err)
		}
	}
	if eu, us := f.spend(t, "EU"), f.spend(t, "US"); eu != 10 || us != 5 {
		t.Errorf("last by region: EU %v, US %v; want 10 and 5", eu, us)
	}
	// Sync totals every cell again, after the US record.
	if res := ps.RepostTable(ctx, f.form.ID, f.userID); res.Processed != 3 {
		t.Fatalf("Sync posted %d records, want 3", res.Processed)
	}
	if eu, us := f.spend(t, "EU"), f.spend(t, "US"); eu != 10 || us != 5 {
		t.Errorf("last by region after Sync: EU %v, US %v; want 10 and 5", eu, us)
	}
}

// A count naming no field counts every record. It counted none, and Sync
// said nothing was skipped (2026-12-01).
func TestCountWithoutAFieldCountsEveryRecord(t *testing.T) {
	f := setupImport(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE model.form_metric_mapping SET aggregation='count', source_field='' WHERE id=$1::uuid`, f.mapping); err != nil {
		t.Fatal(err)
	}
	ps := recordpost.OnPool(f.pool, logger.New("test"))
	if _, err := ps.Import(ctx, recordpost.ImportRequest{Form: f.form, CreatorID: f.userID,
		Header: []string{"region", "amount"}, Rows: spendRows("10", "", "5"), Inline: true}); err != nil { // EU, US (no amount), EU
		t.Fatal(err)
	}
	if eu, us := f.spend(t, "EU"), f.spend(t, "US"); eu != 2 || us != 1 {
		t.Errorf("records counted by region: EU = %v, US = %v; want 2 and 1", eu, us)
	}
}

// A record its row filter leaves out posts no text: a text posting ignored
// the filter, which only numbers applied.
func TestRowFilterAppliesToATextPosting(t *testing.T) {
	f := setupImport(t)
	ctx := context.Background()
	var revID, gridID, noteID string
	if err := f.pool.QueryRow(ctx, `SELECT revision_id::text FROM model.form_def WHERE id=$1::uuid`, f.form.ID).Scan(&revID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT grid_id::text FROM model.grid_metric WHERE metric_id=$1::uuid`, f.metricID).Scan(&gridID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO model.metric_def (model_id, revision_id, name, is_input, agg_rule, format)
		VALUES ($1::uuid,$2::uuid,'note',true,'none','text') RETURNING id::text`, f.form.ModelID, revID).Scan(&noteID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO model.grid_metric (grid_id, metric_id) VALUES ($1::uuid,$2::uuid)`, gridID, noteID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO model.form_metric_mapping (model_id, revision_id, form_id, grid_id, name, source_field,
		target_metric_id, aggregation, dimension_mappings, row_filter)
		VALUES ($1::uuid,$2::uuid,$3::uuid,$4::uuid,'note','code',$5::uuid,'last',jsonb_build_object($6::text,'region'),
		        '[{"field":"region","is":["EU"]}]'::jsonb)`,
		f.form.ModelID, revID, f.form.ID, gridID, noteID, f.regionDim); err != nil {
		t.Fatal(err)
	}
	ps := recordpost.OnPool(f.pool, logger.New("test"))
	if _, err := ps.Import(ctx, recordpost.ImportRequest{Form: f.form, CreatorID: f.userID,
		Header: []string{"region", "amount"}, Rows: spendRows("10", "20"), Inline: true}); err != nil { // EU, US
		t.Fatal(err)
	}
	n := f.count(t, `SELECT count(*) FROM runtime.fact_input WHERE metric_id=$1::uuid AND dim_members->>$2 = 'US'`, noteID, f.regionDim)
	m := f.count(t, `SELECT count(*) FROM runtime.fact_input WHERE metric_id=$1::uuid AND dim_members->>$2 = 'EU'`, noteID, f.regionDim)
	if n != 0 || m != 1 {
		t.Errorf("text cells: US %v, EU %v; want 0 (filtered out) and 1", n, m)
	}
}
