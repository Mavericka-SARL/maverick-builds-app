package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// A security-sensitive account change commits with its audit record or not
// at all (O217): with the record refused, disabling, granting a role,
// revoking it and deleting the account each fail and change nothing; with
// it allowed, each goes through and is recorded. Before, each committed
// first and wrote its record after, so a failure there lost the record and
// kept the change.
func TestAccountChangesCommitWithTheirAuditRecord(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	t.Setenv("DEV_MODE", "true")
	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	cust := q(`INSERT INTO core.customer (name) VALUES ('Audit Co') RETURNING id::text`)
	ws := q(`INSERT INTO core.workspace (customer_id, name) VALUES ($1::uuid, 'Main') RETURNING id::text`, cust)
	ta := q(`INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id) VALUES ('atomic-ta', 'ta@atomic.test', 'Tia', $1::uuid) RETURNING id::text`, cust)
	q(`INSERT INTO identity.role_assignment (user_id, role, workspace_id) VALUES ($1::uuid, 'tenant_admin', $2::uuid) RETURNING id::text`, ta, ws)
	bu := q(`INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id) VALUES ('atomic-bu', 'bo@atomic.test', 'Bo', $1::uuid) RETURNING id::text`, cust)
	q(`INSERT INTO identity.role_assignment (user_id, role, workspace_id) VALUES ($1::uuid, 'business_user', $2::uuid) RETURNING id::text`, bu, ws)
	srv := httptest.NewServer(NewHandler(logger.New("test"), pool, nil))
	t.Cleanup(srv.Close)
	send := func(method, path string, body any) int {
		t.Helper()
		var buf []byte
		if body != nil {
			buf, _ = json.Marshal(body)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(buf))
		req.Header.Set("X-Dev-User", "atomic-ta")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	state := func() string {
		return q(`SELECT (disabled_at IS NOT NULL)::text || '/' || (SELECT count(*) FROM identity.role_assignment WHERE user_id = u.id)::text
			FROM identity.user u WHERE id = $1::uuid UNION ALL SELECT 'deleted' LIMIT 1`, bu)
	}
	recorded := func(event string) string {
		return q(`SELECT count(*)::text FROM audit.audit_event WHERE event_type = $1 AND resource_id = $2`, event, bu)
	}
	changes := []struct {
		name, method, path, event string
		body                      any
	}{
		{"disable", http.MethodPost, "/api/admin/users/" + bu + "/disable", "user.disabled", nil},
		{"grant", http.MethodPost, "/api/admin/users/" + bu + "/roles", "user.role_granted", map[string]string{"role": "business_admin", "workspace_id": ws}},
	}

	if _, err := pool.Exec(ctx, `
		CREATE FUNCTION audit.refuse_for_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit store refused'; END $$;
		CREATE TRIGGER refuse_for_test BEFORE INSERT ON audit.audit_event FOR EACH ROW EXECUTE FUNCTION audit.refuse_for_test()`); err != nil {
		t.Fatal(err)
	}
	before := state()
	for _, c := range changes {
		if code := send(c.method, c.path, c.body); code < 500 {
			t.Errorf("%s with its record refused: %d, want a failure", c.name, code)
		}
	}
	if code := send(http.MethodDelete, "/api/admin/users/"+bu+"/roles/business_user?workspace_id="+ws, nil); code < 500 {
		t.Errorf("revoke with its record refused: %d, want a failure", code)
	}
	if code := send(http.MethodDelete, "/api/admin/users/"+bu, nil); code < 500 {
		t.Errorf("delete with its record refused: %d, want a failure", code)
	}
	if after := state(); after != before {
		t.Fatalf("changes went through without their records: %s -> %s", before, after)
	}

	if _, err := pool.Exec(ctx, `DROP TRIGGER refuse_for_test ON audit.audit_event`); err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if code := send(c.method, c.path, c.body); code != http.StatusOK {
			t.Fatalf("%s: %d", c.name, code)
		}
		if n := recorded(c.event); n != "1" {
			t.Fatalf("%s recorded %s time(s)", c.name, n)
		}
	}
	if code := send(http.MethodDelete, "/api/admin/users/"+bu+"/roles/business_user?workspace_id="+ws, nil); code != http.StatusOK || recorded("user.role_revoked") != "1" {
		t.Fatalf("revoke: %d, recorded %s", code, recorded("user.role_revoked"))
	}
	if code := send(http.MethodDelete, "/api/admin/users/"+bu, nil); code != http.StatusOK || recorded("user.deleted") != "1" || state() != "deleted" {
		t.Fatalf("delete: %d, recorded %s, %s", code, recorded("user.deleted"), state())
	}
}
