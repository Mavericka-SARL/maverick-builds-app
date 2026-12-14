package plan

import (
	"context"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// A results index that inserts or recalculation have left well past a
// fresh build's size is rebuilt online, and gives the space back; a freshly
// rebuilt one is left alone, and so is an index that deduplicates (O003).
func TestBloatedResultIndexesAreRebuilt(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	cust := q(`INSERT INTO core.customer (name) VALUES ('Bloat') RETURNING id::text`)
	app := q(`INSERT INTO core.application (customer_id, name, mode) VALUES ($1::uuid, 'App', 'planning') RETURNING id::text`, cust)
	model := q(`INSERT INTO core.model (application_id, name) VALUES ($1::uuid, 'Plan') RETURNING id::text`, app)
	rev := q(`INSERT INTO model.revision (model_id, name) VALUES ($1::uuid, 'Working') RETURNING id::text`, model)
	metric := q(`INSERT INTO model.metric_def (model_id, revision_id, name, is_input, agg_rule) VALUES ($1::uuid, $2::uuid, 'Margin', false, 'sum') RETURNING id::text`, model, rev)
	exec(`SELECT runtime.add_revision_parts($1::uuid)`, rev)
	exec(`INSERT INTO runtime.calc_result (model_id, revision_id, dim_members, metric_id, value)
		SELECT $1::uuid, $2::uuid, jsonb_build_object('region', 'R' || i, 'month', 'M' || (i % 12), 'scenario', 'Plan'), $3::uuid, i
		FROM generate_series(1, 150000) i`, model, rev, metric)
	exec(`ANALYZE runtime.calc_result`)
	// An index filled by inserts is already well past a fresh build's size
	// (pages split half full): rebuilt; then nothing is left to do.
	if done, err := RebuildBloatedIndexes(ctx, pool, nil); err != nil || len(done) == 0 {
		t.Fatalf("insert-built indexes: rebuilt %v, %v", done, err)
	}
	if done, err := RebuildBloatedIndexes(ctx, pool, nil); err != nil || len(done) != 0 {
		t.Fatalf("freshly rebuilt indexes: rebuilt again %v, %v", done, err)
	}

	// A rebuild cut short leaves an invalid copy of the index behind (here a
	// unique build that fails on duplicates): the next pass drops it.
	part := q(`SELECT c.oid::regclass::text FROM pg_inherits p JOIN pg_class c ON c.oid = p.inhrelid
		WHERE p.inhparent = 'runtime.calc_result'::regclass AND pg_get_expr(c.relpartbound, c.oid) <> 'DEFAULT'`)
	if _, err := pool.Exec(ctx, `CREATE UNIQUE INDEX CONCURRENTLY calc_result_leftover_ccnew ON `+part+` (metric_id)`); err == nil {
		t.Fatal("the unique build on duplicates succeeded")
	}
	if n := q(`SELECT count(*)::text FROM pg_index WHERE NOT indisvalid`); n != "1" {
		t.Fatalf("invalid indexes before the pass = %s, want the leftover", n)
	}
	if _, err := RebuildBloatedIndexes(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if n := q(`SELECT count(*)::text FROM pg_index WHERE NOT indisvalid`); n != "0" {
		t.Fatalf("invalid indexes after the pass = %s, want none", n)
	}

	// Three recalculations, each replacing every result, as a pass does.
	for range 3 {
		exec(`UPDATE runtime.calc_result SET value = value + 1, calc_at = now() WHERE revision_id = $1::uuid`, rev)
		exec(`VACUUM runtime.calc_result`)
	}
	exec(`ANALYZE runtime.calc_result`)
	size := func(like string) int64 {
		t.Helper()
		var b int64
		if err := pool.QueryRow(ctx, `SELECT pg_relation_size(i.indexrelid) FROM pg_index i
			JOIN pg_inherits p ON p.inhrelid = i.indrelid AND p.inhparent = 'runtime.calc_result'::regclass
			JOIN pg_class c ON c.oid = i.indrelid AND pg_get_expr(c.relpartbound, c.oid) <> 'DEFAULT'
			WHERE i.indexrelid::regclass::text LIKE $1`, like).Scan(&b); err != nil {
			t.Fatalf("%s: %v", like, err)
		}
		return b
	}
	before := size("%model_id_revision_id_metric%")
	// One that was rebuilt lately is left alone.
	if done, err := RebuildBloatedIndexes(ctx, pool, func(string) bool { return true }); err != nil || len(done) != 0 {
		t.Fatalf("skipped indexes: rebuilt %v, %v", done, err)
	}
	done, err := RebuildBloatedIndexes(ctx, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	after := size("%model_id_revision_id_metric%")
	t.Logf("main index %d KB -> %d KB; rebuilt %+v", before>>10, after>>10, done)
	var main bool
	for _, r := range done {
		if strings.Contains(r.Index, "metric_id_idx") {
			t.Errorf("the deduplicating metric index was rebuilt: %+v", r)
		}
		if strings.Contains(r.Index, "model_id_revision_id_metric") {
			main = r.After < r.Before
		}
	}
	if !main || after*3 > before*2 {
		t.Fatalf("the main index went from %d to %d bytes (rebuilt %+v)", before, after, done)
	}
	if n := q(`SELECT count(*)::text FROM pg_index i JOIN pg_inherits p ON p.inhrelid = i.indrelid
		WHERE p.inhparent = 'runtime.calc_result'::regclass AND NOT i.indisvalid`); n != "0" {
		t.Fatalf("%s invalid index(es) left", n)
	}
	// Rebuilt, they are what a fresh build is: nothing to do again.
	if done, err := RebuildBloatedIndexes(ctx, pool, nil); err != nil || len(done) != 0 {
		t.Fatalf("second pass: rebuilt %v, %v", done, err)
	}
}
