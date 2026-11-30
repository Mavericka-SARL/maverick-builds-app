package migrations_test

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	"github.com/mavericks-engine/mavericks/migrations"
)

// TestCalcResultMembersHash204 applies every migration. The hash index on
// calc_result's members is on the default part and on a revision's own part
// made afterwards by runtime.add_revision_parts, and the totals read
// (dim_members = '{}', no metric named) can use it instead of scanning the
// part.
func TestCalcResultMembersHash204(t *testing.T) {
	ctx := context.Background()
	adminDSN := testdb.AdminDSN(t)
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("membershash204_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	cfg, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = name
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for _, f := range files {
		sql, err := fs.ReadFile(migrations.FS, f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}
	hashed := func(table string) bool {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, `
			SELECT count(*) FROM pg_index i
			JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_am am ON am.oid = ic.relam
			WHERE i.indrelid = $1::regclass AND am.amname = 'hash'
			  AND pg_get_indexdef(i.indexrelid) LIKE '%(dim_members)%'`, table).Scan(&n); err != nil {
			t.Fatalf("index of %s: %v", table, err)
		}
		return n == 1
	}
	if !hashed("runtime.calc_result_default") {
		t.Fatal("the default part has no hash index on dim_members")
	}

	customer, app, model, rev := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO core.customer (id, name) VALUES ($1::uuid, 'Acme')`, customer)
	exec(`INSERT INTO core.application (id, customer_id, name, mode) VALUES ($1::uuid, $2::uuid, 'Plan', 'planning')`, app, customer)
	exec(`INSERT INTO core.model (id, application_id, name) VALUES ($1::uuid, $2::uuid, 'Budget')`, model, app)
	exec(`INSERT INTO model.revision (id, model_id, name) VALUES ($1::uuid, $2::uuid, 'Revision 1')`, rev, model)
	metrics := []string{uuid.NewString(), uuid.NewString()}
	for _, m := range metrics {
		exec(`INSERT INTO model.metric_def (id, model_id, revision_id, name) VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`, m, model, rev, "m"+m[:8])
		// a total and many leaves per metric, so a scan would be the costly way
		exec(`INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value)
		      SELECT $1::uuid, $2::uuid, $3::uuid, jsonb_build_object('region', 'R' || g), g FROM generate_series(1, 5000) g
		      UNION ALL SELECT $1::uuid, $2::uuid, $3::uuid, '{}'::jsonb, 5000`, model, rev, m)
	}
	var done bool
	if err := conn.QueryRow(ctx, `SELECT runtime.add_revision_parts($1::uuid)`, rev).Scan(&done); err != nil || !done {
		t.Fatalf("add_revision_parts: done=%v err=%v", done, err)
	}
	part := "runtime.calc_result_" + strings.ReplaceAll(rev, "-", "")
	if !hashed(part) {
		t.Fatalf("revision part %s has no hash index on dim_members", part)
	}
	exec(`ANALYZE ` + part)

	var plan strings.Builder
	rows, err := conn.Query(ctx, `EXPLAIN SELECT DISTINCT ON (metric_id) metric_id::text, value
		FROM runtime.calc_result WHERE model_id=$1::uuid AND revision_id=$2::uuid AND dim_members = '{}'::jsonb
		ORDER BY metric_id, calc_at DESC`, model, rev)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if strings.Contains(plan.String(), "Seq Scan") || !strings.Contains(plan.String(), "dim_members") {
		t.Errorf("the totals read still scans its part:\n%s", plan.String())
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM runtime.calc_result
		WHERE model_id=$1::uuid AND revision_id=$2::uuid AND dim_members = '{}'::jsonb`, model, rev).Scan(&n); err != nil || n != len(metrics) {
		t.Errorf("totals rows = %d (err %v), want %d", n, err, len(metrics))
	}
}
