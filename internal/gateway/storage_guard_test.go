package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/plan"
)

// A Playground workspace is refused the write that would take it past its
// storage limit, and told so: the whole file, not the part that fits, and
// on any path (a member import over HTTP, facts written straight into the
// database). Deleting a model gives the disk back in the background, and
// moving the workspace to an edition without a limit lifts the guard at
// once.
func TestStorageLimitRefusesTheWriteThatWouldCrossIt(t *testing.T) {
	f := newDedicatedFixture(t, Deps{Signup: SignupConfig{Playground: true}})
	id, workspace, tctx := f.tenantOn(t, "Playground Co", "enterprise")
	pool, err := f.router.Pool(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(tctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	app := seedApp(t, tctx, pool, id, workspace)
	kept := seedModel(t, tctx, pool, app, "Kept", 3000)
	deleted := seedModel(t, tctx, pool, app, "To delete", 60000)
	// The revisions' own parts now, as the background compaction would make them at any moment
	// (runtime.add_revision_parts, migration 177): moving 63,000 rows out of the default part and
	// building their part's indexes changed the figure by several MB while the test ran, across the
	// 2 MB margin below (CI, 2026-11-30, with migration 204's hash index).
	if _, err := pool.Exec(tctx, `SELECT runtime.add_revision_parts(id) FROM model.revision`); err != nil {
		t.Fatal(err)
	}
	analyze(t, tctx, pool)
	f.seed(t, tctx, "pg-dev", "dev@playground.test", "Dana", "developer", workspace)
	dev := call{persona: "pg-dev", tenant: id, app: app}

	// The Community Edition's limit, a little above what the workspace
	// holds once its figure stops moving; the workspace moves onto it and
	// the guard goes on at once. The headroom was 2 MB over a figure taken
	// at once, and background work squeezed the small file out of it on a
	// busy CI server (O102): 4 MB over a settled figure, and a refused file
	// well past it.
	base := settledStorage(t, tctx, pool, id)
	limitMB := int(base>>20) + 4
	setCommunityLimit(t, f, limitMB)
	if code, body := do(t, f.srv, f.pa, http.MethodPatch, "/api/admin/tenants/"+id, map[string]string{"plan": "community"}); code != http.StatusOK {
		t.Fatalf("move to community: %d %s", code, body)
	}
	if n := q(`SELECT count(*)::text FROM pg_trigger WHERE tgname = 'storage_guard' AND tgparentid = 0`); n != "5" {
		t.Fatalf("storage guards after the move = %s, want 5", n)
	}

	// The AI Advisor's documents count too: a business admin's 6 MB file
	// would cross the limit and is refused with the guard's sentence; a
	// small one goes through.
	f.seed(t, tctx, "pg-ba", "ba@playground.test", "Bea", "business_admin", workspace)
	uploadDoc := func(size int) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "policy.txt")
		_, _ = fw.Write(bytes.Repeat([]byte("Promotions run at most four weeks. "), size/35+1)[:size])
		_ = mw.WriteField("model_ids", kept)
		_ = mw.Close()
		req, _ := http.NewRequestWithContext(tctx, http.MethodPost, f.srv.URL+"/api/business-admin/documents", &buf)
		req.Header.Set("X-Dev-User", "pg-ba")
		req.Header.Set("X-Tenant-Id", id)
		req.Header.Set("X-App-Id", app)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if code, body := uploadDoc(6 << 20); code != http.StatusPaymentRequired || !strings.Contains(body, "Not saved") {
		t.Fatalf("a 6 MB document past the limit: %d %s", code, body)
	}
	if code, body := uploadDoc(1000); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("a small document: %d %s", code, body)
	}

	// A small member file goes through.
	rev := q(`SELECT id::text FROM model.revision WHERE model_id = $1::uuid`, kept)
	code, body := do(t, f.srv, dev, http.MethodPost, "/api/developer/dimensions", map[string]any{"name": "region", "revision_id": rev})
	var dim struct {
		ID string `json:"id"`
	}
	if code != http.StatusOK && code != http.StatusCreated || json.Unmarshal(body, &dim) != nil || dim.ID == "" {
		t.Fatalf("create dimension: %d %s", code, body)
	}
	if code, body := do(t, f.srv, dev, http.MethodPost, "/api/import/dimension-members",
		map[string]any{"dimension_id": dim.ID, "csv": "code,label\nN,North\nS,South\n"}); code != http.StatusOK {
		t.Fatalf("small member file: %d %s", code, body)
	}

	// A file that would cross the limit is refused whole, with the reason.
	var csv strings.Builder
	csv.WriteString("code,label\n")
	for i := range 80000 {
		fmt.Fprintf(&csv, "M%05d,Member number %d with a long enough label to weigh something\n", i, i)
	}
	code, body = do(t, f.srv, dev, http.MethodPost, "/api/import/dimension-members", map[string]any{"dimension_id": dim.ID, "csv": csv.String()})
	var refusal struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(body, &refusal)
	t.Logf("refused: %d %s", code, refusal.Error)
	if code != http.StatusPaymentRequired || refusal.Code != "plan_limit" ||
		!strings.HasPrefix(refusal.Error, "Not saved: this would take the workspace to about ") ||
		!strings.Contains(refusal.Error, fmt.Sprintf("The Community Edition allows %d MB of storage.", limitMB)) {
		t.Fatalf("member file over the limit: %d %s", code, body)
	}
	if n := q(`SELECT count(*)::text FROM model.dimension_member WHERE dimension_id = $1::uuid`, dim.ID); n != "2" {
		t.Fatalf("members after the refused file = %s, want the 2 from before", n)
	}

	// Facts written straight into the database meet the same guard.
	_, err = pool.Exec(tctx, `INSERT INTO runtime.fact_input (model_id, revision_id, dim_members, metric_id, value)
		SELECT model_id, revision_id, dim_members, metric_id, value FROM runtime.fact_input`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != plan.StorageGuardCode {
		t.Fatalf("doubling the facts: %v, want the storage guard", err)
	}

	// Deleting a model: the figure falls at once. The disk goes back with
	// the weekly pg_repack job (deploy/docker/pg-backup/pg-repack.sh),
	// online: the delete's compaction only vacuums, since rewriting here
	// locked each table for the whole rewrite (owner's decision I9,
	// 2026-11-10). The files must not grow for the delete.
	files := func() int64 {
		var b int64
		if err := pool.QueryRow(tctx, `SELECT pg_database_size(current_database())`).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := files()
	if code, body := do(t, f.srv, call{persona: "held-pa", tenant: id}, http.MethodDelete, "/api/admin/models/"+deleted, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	time.Sleep(2 * time.Second) // the compaction runs after the answer
	t.Logf("database files %d MB before the delete, %d MB after", before>>20, files()>>20)
	if after := files(); after > before+1<<20 {
		t.Fatalf("database files %d after deleting most of the data, were %d: the delete grew them", after, before)
	}

	// An edition without a limit takes the guard off at once.
	if code, body := do(t, f.srv, f.pa, http.MethodPatch, "/api/admin/tenants/"+id, map[string]string{"plan": "enterprise"}); code != http.StatusOK {
		t.Fatalf("move to enterprise: %d %s", code, body)
	}
	if n := q(`SELECT count(*)::text FROM pg_trigger WHERE tgname = 'storage_guard'`); n != "0" {
		t.Fatalf("storage guards on enterprise = %s, want none", n)
	}
	if code, body := do(t, f.srv, dev, http.MethodPost, "/api/import/dimension-members", map[string]any{"dimension_id": dim.ID, "csv": csv.String()}); code != http.StatusOK {
		t.Fatalf("the same file on enterprise: %d %s", code, body)
	}
}

// settledStorage is the workspace's storage figure once two readings a
// second apart agree within 64 KB, or after 30 s.
func settledStorage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) int64 {
	t.Helper()
	prev, err := plan.StorageBytes(ctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		time.Sleep(time.Second)
		cur, err := plan.StorageBytes(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		if d := cur - prev; d > -64<<10 && d < 64<<10 {
			return cur
		}
		prev = cur
	}
	return prev
}

// setCommunityLimit sets the Community Edition's storage limit as the
// platform admin does.
func setCommunityLimit(t *testing.T, f *dedicatedFixture, mb int) {
	t.Helper()
	code, body := do(t, f.srv, f.pa, http.MethodGet, "/api/admin/plans", nil)
	var plans []plan.Plan
	if code != http.StatusOK || json.Unmarshal(body, &plans) != nil {
		t.Fatalf("plans: %d %s", code, body)
	}
	for _, p := range plans {
		if p.Key == "community" {
			p.Limits.MaxStorageMB = mb
			if code, body := do(t, f.srv, f.pa, http.MethodPut, "/api/admin/plans/community", p); code != http.StatusOK {
				t.Fatalf("set community limit: %d %s", code, body)
			}
		}
	}
	f.plans.InvalidateAll()
}

// Two writes at once cannot together pass the limit, and a row much wider
// than its table's average counts for its own size (O143). Before, each
// transaction measured the room left on its own and priced its rows at the
// table's average: both writes below went through, and so did the wide
// member, leaving the workspace over its limit until the next sweep.
func TestStorageGuardMeasuresWritesOneAfterAnother(t *testing.T) {
	f := newDedicatedFixture(t, Deps{Signup: SignupConfig{Playground: true}})
	id, workspace, tctx := f.tenantOn(t, "Race Co", "enterprise")
	pool, err := f.router.Pool(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(tctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	app := seedApp(t, tctx, pool, id, workspace)
	model := seedModel(t, tctx, pool, app, "Base", 3000)
	if _, err := pool.Exec(tctx, `SELECT runtime.add_revision_parts(id) FROM model.revision`); err != nil {
		t.Fatal(err)
	}
	analyze(t, tctx, pool)
	base, err := plan.StorageBytes(tctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	setCommunityLimit(t, f, int(base>>20)+2)
	if code, body := do(t, f.srv, f.pa, http.MethodPatch, "/api/admin/tenants/"+id, map[string]string{"plan": "community"}); code != http.StatusOK {
		t.Fatalf("move to community: %d %s", code, body)
	}
	rev := q(`SELECT id::text FROM model.revision WHERE model_id = $1::uuid`, model)
	metric := q(`SELECT id::text FROM model.metric_def WHERE model_id = $1::uuid`, model)
	room, _ := strconv.ParseFloat(q(`SELECT (c.storage_limit_bytes - runtime.storage_used())::text FROM core.customer c WHERE c.id = $1::uuid`, id), 64)
	perRow, _ := strconv.ParseFloat(q(`SELECT runtime.bytes_per_row('runtime.fact_input'::regclass)::text`), 64)
	rows := int(room * 0.6 / perRow) // each write fits alone; the two together do not
	t.Logf("room %.0f KB, %.0f bytes a row: two writes of %d rows", room/1024, perRow, rows)

	insert := `INSERT INTO runtime.fact_input (model_id, revision_id, dim_members, metric_id, value)
		SELECT $1::uuid, $2::uuid, jsonb_build_object('w', $3 || i), $4::uuid, i FROM generate_series(1, $5::int) i`
	first, err := pool.Begin(tctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(tctx) //nolint:errcheck // a no-op after Commit
	if _, err := first.Exec(tctx, insert, model, rev, "a", metric, rows); err != nil {
		t.Fatalf("first write alone: %v", err)
	}
	second := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(tctx)
		if err != nil {
			second <- err
			return
		}
		defer tx.Rollback(tctx) //nolint:errcheck // a no-op after Commit
		if _, err := tx.Exec(tctx, insert, model, rev, "b", metric, rows); err != nil {
			second <- err
			return
		}
		second <- tx.Commit(tctx)
	}()
	time.Sleep(500 * time.Millisecond) // the second write is under way
	if err := first.Commit(tctx); err != nil {
		t.Fatalf("first write: %v", err)
	}
	var pgErr *pgconn.PgError
	if err := <-second; !errors.As(err, &pgErr) || pgErr.Code != plan.StorageGuardCode {
		t.Fatalf("the second write at the same moment: %v, want the storage guard's refusal", err)
	}

	// One member whose label alone is wider than the room left.
	dim := q(`INSERT INTO model.dimension_def (model_id, revision_id, name, agg_rule) VALUES ($1::uuid, $2::uuid, 'Wide', 'sum') RETURNING id::text`, model, rev)
	_, err = pool.Exec(tctx, `INSERT INTO model.dimension_member (dimension_id, code, label)
		SELECT $1::uuid, 'WIDE', string_agg(md5(i::text || random()::text), '') FROM generate_series(1, 100000) i`, dim)
	if !errors.As(err, &pgErr) || pgErr.Code != plan.StorageGuardCode {
		t.Fatalf("a 3 MB label with %.0f KB left: %v, want the storage guard's refusal", (room*0.4)/1024, err)
	}
}
