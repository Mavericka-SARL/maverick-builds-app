package migrations_test

import (
	"context"
	"encoding/json"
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

// TestGridChangeScopes211 applies every migration. A value written into a
// grid's tables is logged by metric with the members it names, and does not
// move the model's other generation; a statement of more than 5,000 rows of
// one metric is logged as every cell; a member is logged by its dimension; a
// dimension's definition, and a record of a table naming an editor field,
// move the other generation, a record of any other table does not; data_generation still counts everything; and pruning keeps
// the other generation.
func TestGridChangeScopes211(t *testing.T) {
	ctx := context.Background()
	adminDSN := testdb.AdminDSN(t)
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("gridscopes211_%d", time.Now().UnixNano())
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
	one := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := conn.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		return s
	}

	customer, app, model := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO core.customer (id, name) VALUES ($1::uuid, 'Acme')`, customer)
	exec(`INSERT INTO core.application (id, customer_id, name, mode) VALUES ($1::uuid, $2::uuid, 'Plan', 'planning')`, app, customer)
	exec(`INSERT INTO core.model (id, application_id, name) VALUES ($1::uuid, $2::uuid, 'Budget')`, model, app)
	rev := one(`INSERT INTO model.revision (model_id, name) VALUES ($1::uuid, 'Revision 1') RETURNING id::text`, model)
	product := one(`INSERT INTO model.dimension_def (model_id, name, revision_id) VALUES ($1::uuid, 'product', $2::uuid) RETURNING id::text`, model, rev)
	month := one(`INSERT INTO model.dimension_def (model_id, name, revision_id) VALUES ($1::uuid, 'month', $2::uuid) RETURNING id::text`, model, rev)
	units := one(`INSERT INTO model.metric_def (model_id, name, is_input, agg_rule, revision_id) VALUES ($1::uuid, 'units', true, 'sum', $2::uuid) RETURNING id::text`, model, rev)
	revenue := one(`INSERT INTO model.metric_def (model_id, name, is_input, agg_rule, revision_id) VALUES ($1::uuid, 'revenue', false, 'sum', $2::uuid) RETURNING id::text`, model, rev)

	gen := func(fn string) int64 {
		t.Helper()
		var g int64
		if err := conn.QueryRow(ctx, `SELECT runtime.`+fn+`($1::uuid)`, model).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	type logged struct {
		metric string
		scope  *string
	}
	since := func(seq int64) ([]logged, int64) {
		t.Helper()
		rows, err := conn.Query(ctx, `SELECT seq, metric_id::text, scope::text FROM runtime.value_change WHERE model_id = $1::uuid AND seq > $2 ORDER BY seq`, model, seq)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []logged
		last := seq
		for rows.Next() {
			var l logged
			if err := rows.Scan(&last, &l.metric, &l.scope); err != nil {
				t.Fatal(err)
			}
			out = append(out, l)
		}
		return out, last
	}

	otherBefore, dataBefore := gen("other_generation"), gen("data_generation")

	// Two typed cells of one metric in one statement: one row, both members.
	exec(`INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value) VALUES
		($1::uuid, $2::uuid, $3::uuid, jsonb_build_object($4::text, 'A', $5::text, 'JAN'), 10),
		($1::uuid, $2::uuid, $3::uuid, jsonb_build_object($4::text, 'B', $5::text, 'JAN'), 20)`, model, rev, units, product, month)
	got, last := since(0)
	if len(got) != 1 || got[0].metric != units || got[0].scope == nil {
		t.Fatalf("two typed cells logged %+v, want one row of units with its members", got)
	}
	var groups []struct {
		Keys  []string            `json:"k"`
		Codes map[string][]string `json:"c"`
	}
	if err := json.Unmarshal([]byte(*got[0].scope), &groups); err != nil || len(groups) != 1 {
		t.Fatalf("scope %s: %v", *got[0].scope, err)
	}
	if fmt.Sprint(groups[0].Codes[product]) != "[A B]" || fmt.Sprint(groups[0].Codes[month]) != "[JAN]" || len(groups[0].Keys) != 2 {
		t.Fatalf("scope %s: want products A, B and month JAN", *got[0].scope)
	}
	if g := gen("other_generation"); g != otherBefore {
		t.Fatalf("a typed cell moved the other generation %d -> %d", otherBefore, g)
	}
	if g := gen("data_generation"); g == dataBefore {
		t.Fatal("a typed cell left data_generation as it was: every other ETag relies on it")
	}

	// A result's leaves and its '{}' total: a group naming no dimension.
	exec(`INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value) VALUES
		($1::uuid, $2::uuid, $3::uuid, jsonb_build_object($4::text, 'A'), 100), ($1::uuid, $2::uuid, $3::uuid, '{}'::jsonb, 100)`, model, rev, revenue, product)
	got, last = since(last)
	if len(got) != 1 || got[0].metric != revenue || got[0].scope == nil || !strings.Contains(*got[0].scope, `"k": []`) {
		t.Fatalf("a result and its total logged %+v, want revenue with a group naming no dimension", got)
	}

	// A whole metric written at once: every cell.
	exec(`INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value)
		SELECT $1::uuid, $2::uuid, $3::uuid, jsonb_build_object($4::text, 'P' || g), g FROM generate_series(1, 5001) g`, model, rev, revenue, product)
	got, _ = since(last)
	if len(got) != 1 || got[0].scope != nil {
		t.Fatalf("5,001 rows logged %+v, want one row naming every cell", got)
	}
	if g := gen("other_generation"); g != otherBefore {
		t.Fatalf("results moved the other generation %d -> %d", otherBefore, g)
	}

	// A member: logged by its dimension, not the other generation.
	exec(`INSERT INTO model.dimension_member (dimension_id, code, label) VALUES ($1::uuid, 'C', 'C')`, product)
	if g := gen("other_generation"); g != otherBefore {
		t.Fatalf("a member moved the other generation %d -> %d", otherBefore, g)
	}
	if n := one(`SELECT count(*)::text FROM runtime.member_change WHERE model_id = $1::uuid AND dimension_id = $2::uuid`, model, product); n != "1" {
		t.Fatalf("member changes logged for product: %s, want 1", n)
	}
	exec(`UPDATE model.dimension_member SET label = 'Cee' WHERE dimension_id = $1::uuid AND code = 'C'`, product)
	if n := one(`SELECT count(*)::text FROM runtime.member_change WHERE model_id = $1::uuid AND dimension_id = $2::uuid`, model, product); n != "2" {
		t.Fatalf("member changes logged for product after a label: %s, want 2", n)
	}
	// A dimension's definition is the other generation's.
	exec(`UPDATE model.dimension_def SET name = 'products' WHERE id = $1::uuid`, product)
	if g := gen("other_generation"); g == otherBefore {
		t.Fatal("a dimension renamed left the other generation as it was")
	}

	// Records: of a table without an editor field, nothing; with one, the
	// other generation (who edits a member).
	plain := one(`INSERT INTO model.form_def (model_id, revision_id, name, label, fields) VALUES ($1::uuid, $2::uuid, 'plain', 'Plain', '[]') RETURNING id::text`, model, rev)
	afterForm := gen("other_generation")
	exec(`INSERT INTO runtime.form_record (form_id, data) VALUES ($1::uuid, '{}')`, plain)
	if g := gen("other_generation"); g != afterForm {
		t.Fatalf("a record of a table without an editor field moved the other generation %d -> %d", afterForm, g)
	}
	editors := one(`INSERT INTO model.form_def (model_id, revision_id, name, label, fields, editor_field) VALUES ($1::uuid, $2::uuid, 'owned', 'Owned', '[]', 'owner') RETURNING id::text`, model, rev)
	afterForm = gen("other_generation")
	exec(`INSERT INTO runtime.form_record (form_id, data) VALUES ($1::uuid, '{}')`, editors)
	if g := gen("other_generation"); g == afterForm {
		t.Fatal("a record of a table naming an editor field left the other generation as it was")
	}

	// The pending counter is not a grid's other change.
	before := gen("other_generation")
	exec(`INSERT INTO runtime.revision_recalc_state (revision_id, requested, updated_at) VALUES ($1::uuid, 1, now())`, rev)
	if g := gen("other_generation"); g != before {
		t.Fatalf("a pending recalculation moved the other generation %d -> %d", before, g)
	}

	// Pruning keeps both generations.
	other, data := gen("other_generation"), gen("data_generation")
	exec(`SELECT runtime.prune_data_changes()`)
	if g := gen("other_generation"); g != other {
		t.Fatalf("pruning moved the other generation %d -> %d", other, g)
	}
	if g := gen("data_generation"); g != data {
		t.Fatalf("pruning moved data_generation %d -> %d", data, g)
	}
	if n := one(`SELECT count(*)::text FROM runtime.other_change`); n != "0" {
		t.Fatalf("other_change rows after pruning: %s", n)
	}
	if n := one(`SELECT count(*)::text FROM runtime.unwatched_data_tables()`); n != "0" {
		t.Fatalf("tables no change trigger watches: %s", n)
	}
}
