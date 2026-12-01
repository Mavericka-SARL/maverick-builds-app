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

// TestRevisionPartsMoveHoldsReads205 applies every migration. A revision's
// rows wait in calc_result's default part; runtime.add_revision_parts moves
// them into the revision's own part inside a transaction held open, and a
// read from another connection starts meanwhile. When the move commits the
// read answers every row: it waited for the move and planned with the new
// part. Before migration 205 it answered none — it planned with the old
// parts, waited on the default part and scanned it after the rows had left.
// A part made with no rows to move takes no lock that holds a read.
func TestRevisionPartsMoveHoldsReads205(t *testing.T) {
	ctx := context.Background()
	adminDSN := testdb.AdminDSN(t)
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("partsmove205_%d", time.Now().UnixNano())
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
	connect := func() *pgx.Conn {
		t.Helper()
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	mover, reader, watcher := connect(), connect(), connect()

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
		if _, err := mover.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := mover.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}

	customer, app, model, metric := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	moved, empty := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO core.customer (id, name) VALUES ($1::uuid, 'Acme')`, customer)
	exec(`INSERT INTO core.application (id, customer_id, name, mode) VALUES ($1::uuid, $2::uuid, 'Plan', 'planning')`, app, customer)
	exec(`INSERT INTO core.model (id, application_id, name) VALUES ($1::uuid, $2::uuid, 'Budget')`, model, app)
	exec(`INSERT INTO model.revision (id, model_id, name) VALUES ($1::uuid, $2::uuid, 'Revision 1'), ($3::uuid, $2::uuid, 'Revision 2')`, moved, model, empty)
	exec(`INSERT INTO model.metric_def (id, model_id, revision_id, name) VALUES ($1::uuid, $2::uuid, $3::uuid, 'amount')`, metric, model, moved)
	exec(`INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value)
	      SELECT $1::uuid, $2::uuid, $3::uuid, jsonb_build_object('region', 'R' || g), g FROM generate_series(1, 3) g`, model, moved, metric)
	var inDefault int
	if err := mover.QueryRow(ctx, `SELECT count(*) FROM runtime.calc_result_default WHERE revision_id = $1::uuid`, moved).Scan(&inDefault); err != nil || inDefault != 3 {
		t.Fatalf("rows in the default part = %d (err %v), want 3", inDefault, err)
	}

	var readerPID int
	if err := reader.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&readerPID); err != nil {
		t.Fatal(err)
	}
	waiting := func() bool {
		t.Helper()
		var n int
		if err := watcher.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE pid = $1 AND NOT granted`, readerPID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}

	// The move, held open.
	tx, err := mover.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var done bool
	if err := tx.QueryRow(ctx, `SELECT runtime.add_revision_parts($1::uuid)`, moved).Scan(&done); err != nil || !done {
		_ = tx.Rollback(ctx)
		t.Fatalf("add_revision_parts: done=%v err=%v", done, err)
	}

	// A read meanwhile: it waits on a lock until the move commits.
	type answer struct {
		n   int
		err error
	}
	got := make(chan answer, 1)
	go func() {
		var a answer
		a.err = reader.QueryRow(ctx, `SELECT count(*) FROM runtime.calc_result WHERE revision_id = $1::uuid`, moved).Scan(&a.n)
		got <- a
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !waiting() {
		if time.Now().After(deadline) {
			_ = tx.Rollback(ctx)
			t.Fatal("the read never waited for the move")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-got:
		if a.err != nil {
			t.Fatalf("read during the move: %v", a.err)
		}
		if a.n != 3 {
			t.Errorf("a read made during the move saw %d rows, want 3", a.n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read did not finish after the move committed")
	}
	part := "calc_result_" + strings.ReplaceAll(moved, "-", "")
	var inPart int
	if err := mover.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM runtime.%s`, part)).Scan(&inPart); err != nil || inPart != 3 {
		t.Errorf("rows in the revision's part = %d (err %v), want 3", inPart, err)
	}

	// Nothing to move: the part is made under the lighter lock, which a read
	// of the table does not wait for.
	tx, err = mover.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `SELECT runtime.add_revision_parts($1::uuid)`, empty).Scan(&done); err != nil || !done {
		t.Fatalf("add_revision_parts with nothing to move: done=%v err=%v", done, err)
	}
	var exclusive int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid()
		AND relation = 'runtime.calc_result'::regclass AND mode = 'AccessExclusiveLock'`).Scan(&exclusive); err != nil {
		t.Fatal(err)
	}
	if exclusive != 0 {
		t.Error("making a part with nothing to move locked the whole table")
	}
	// The revision named as a literal: the planner prunes to its part and
	// never touches the default part, which the call holds.
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var n int
	if err := reader.QueryRow(readCtx, fmt.Sprintf(`SELECT count(*) FROM runtime.calc_result WHERE revision_id = '%s'::uuid`, moved)).Scan(&n); err != nil || n != 3 {
		t.Errorf("a read of another revision while an empty part is made: %d rows, err %v (want 3, no wait)", n, err)
	}
}
