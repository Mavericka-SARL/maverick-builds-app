package query_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// setupDB returns a pool on a fresh database of the shared test container,
// migrated with the real migrations. It used this package's reduced schema
// under testdata/, which drifted from the real one (O231). The pool closes
// with the test; the returned func is kept for the callers' defer.
func setupDB(t *testing.T) (*pgxpool.Pool, func()) {
	t.Helper()
	return testdb.New(t, migrationfs.FS, "."), func() {}
}

// seedModel makes the rows the real schema needs behind a test's fixed ids:
// the model (in a customer, workspace and application), its revision, and
// each user. The reduced schema had no foreign keys to them.
func seedModel(t *testing.T, pool *pgxpool.Pool, modelID, revisionID string, userIDs ...string) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		WITH c AS (INSERT INTO core.customer (name) VALUES ('Test') RETURNING id),
		     w AS (INSERT INTO core.workspace (customer_id, name) SELECT id, 'Test' FROM c RETURNING id, customer_id),
		     a AS (INSERT INTO core.application (workspace_id, customer_id, name, mode) SELECT id, customer_id, 'Test', 'planning' FROM w RETURNING id)
		INSERT INTO core.model (id, application_id, name) SELECT $1::uuid, id, 'Test' FROM a`, modelID); err != nil {
		t.Fatalf("seed model: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO model.revision (id, model_id, name) VALUES ($1::uuid, $2::uuid, 'Working')`, revisionID, modelID); err != nil {
		t.Fatalf("seed revision: %v", err)
	}
	for _, u := range userIDs {
		if _, err := pool.Exec(ctx, `INSERT INTO identity.user (id, keycloak_sub, email, display_name) VALUES ($1::uuid, $1, $1 || '@test.example', 'Tester') ON CONFLICT (id) DO NOTHING`, u); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
}
