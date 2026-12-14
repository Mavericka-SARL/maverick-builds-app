package modeltransfer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// A model import holds what it creates to the checks a save applies: a
// dimension's parent dimension (O080) and a published workflow's steps
// (O079). Each refused import names what is wrong and creates nothing.
func TestImportChecksParentsAndPublishedWorkflows(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	app, user := importTarget(t, ctx, pool)
	run := func(pkg Package) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, _, err := Import(ctx, tx, ImportRequest{ApplicationID: app, Package: pkg}, user)
			return err
		})
	}
	models := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM core.model WHERE application_id = $1::uuid`, app).Scan(&n)
		return n
	}

	// Two dimensions each other's parent: a cycle a save refuses.
	cyc := formulaPackage(nil, nil)
	cyc.ModelName = "Cycle"
	a, b := "dim-a", "dim-b"
	cyc.Dimensions = append(cyc.Dimensions,
		Dimension{ID: a, Name: "Area", ParentDimensionID: &b, Members: []Member{{ID: "mem-a", Code: "A1", Label: "A1"}}},
		Dimension{ID: b, Name: "Block", ParentDimensionID: &a, Members: []Member{{ID: "mem-b", Code: "B1", Label: "B1"}}})
	before := models()
	err := run(cyc)
	if err == nil || !strings.Contains(err.Error(), "Area") && !strings.Contains(err.Error(), "Block") {
		t.Errorf("a cycle of parent dimensions: %v, want a refusal naming the dimension", err)
	}
	if models() != before {
		t.Error("the refused import created a model")
	}

	// A published workflow whose condition names nothing the model has is
	// named in the import's notes: a model exported before a check existed
	// still imports, with the approvals that ran its workflow.
	wf := formulaPackage(nil, nil)
	wf.ModelName = "Bad workflow"
	steps, _ := json.Marshal([]map[string]any{
		{"id": "check", "name": "Over budget?", "type": "condition", "condition": map[string]any{"formula": "no_such_metric > 0"},
			"routes": map[string]any{"true": "check", "false": "check"}},
	})
	wf.Workflows = []Workflow{{ID: "wf-1", Name: "Budget check", SubjectType: "manual", Status: "published", Steps: steps}}
	var notes []string
	wf.Notes = &notes
	if err := run(wf); err != nil {
		t.Fatalf("import with a workflow today's checks refuse: %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT d.status FROM workflow.workflow_def d JOIN model.revision r ON r.id = d.revision_id
		JOIN core.model m ON m.id = r.model_id WHERE m.name = 'Bad workflow' AND d.name = 'Budget check'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "published" {
		t.Errorf("the workflow imported as %q, want published as in the file", status)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "Budget check") || !strings.Contains(notes[0], "no_such_metric") {
		t.Errorf("notes %q, want one naming the workflow and what it names", notes)
	}
}

// An application-level workflow the revision copied is carried once (O239):
// a model imported into an application with a revision-less workflow gets
// its own copy, and its export listed both, so importing it into the same
// application again failed on the revision's unique workflow names.
func TestExportCarriesACopiedAppWorkflowOnce(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	app, user := importTarget(t, ctx, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO workflow.workflow_def (application_id, name, trigger_event, steps, status, created_by, updated_by)
		VALUES ($1::uuid, 'Test Approval', 'manual', '[]'::jsonb, 'draft', $2::uuid, $2::uuid)`, app, user); err != nil {
		t.Fatal(err)
	}
	var modelID, revID string
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		modelID, revID, err = Import(ctx, tx, ImportRequest{ApplicationID: app, Package: formulaPackage(nil, nil)}, user)
		return err
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO workflow.workflow_def (application_id, revision_id, name, trigger_event, steps, status, created_by, updated_by)
		SELECT application_id, $2::uuid, name, trigger_event, steps, status, created_by, updated_by FROM workflow.workflow_def
		WHERE application_id = $1::uuid AND revision_id IS NULL AND name = 'Test Approval'
		  AND NOT EXISTS (SELECT 1 FROM workflow.workflow_def WHERE revision_id = $2::uuid AND name = 'Test Approval')`, app, revID); err != nil {
		t.Fatal(err)
	}
	out, err := CollectExport(ctx, pool, modelID, revID, "")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	n := 0
	for _, wf := range out.Workflows {
		if wf.Name == "Test Approval" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the export carries %d workflows named Test Approval, want 1", n)
	}
	out.ModelName = "Again"
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, _, err := Import(ctx, tx, ImportRequest{ApplicationID: app, Package: *out}, user)
		return err
	}); err != nil {
		t.Errorf("importing the export into the same application: %v", err)
	}
}

// The business roles an imported model's workflows name that the workspace
// lacks are named (O188): a step's assignees and who may start a run; a
// platform role, or a role the workspace has, is not.
func TestMissingWorkflowRolesAreNamed(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	app, user := importTarget(t, ctx, pool)
	pkg := formulaPackage(nil, nil)
	steps, _ := json.Marshal([]map[string]any{
		{"id": "approve", "name": "Approve", "type": "approval", "assignee_roles": []string{"Approvers", "business_admin"}},
	})
	pkg.Workflows = []Workflow{{ID: "wf-1", Name: "Budget round", SubjectType: "manual", Status: "draft", Steps: steps,
		StartRoles: []string{"Planners"}}}
	var revID string
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		_, revID, err = Import(ctx, tx, ImportRequest{ApplicationID: app, Package: pkg}, user)
		return err
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	notes, err := MissingWorkflowRoles(ctx, pool, app, revID)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "Budget round") || !strings.Contains(notes[0], "Approvers, Planners") ||
		strings.Contains(notes[0], "business_admin") {
		t.Errorf("notes %q, want one naming Approvers and Planners for Budget round", notes)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO identity.business_role (workspace_id, name)
		SELECT workspace_id, r FROM core.application, unnest(ARRAY['approvers', 'Planners']) r WHERE id = $1::uuid`, app); err != nil {
		t.Fatal(err)
	}
	if notes, err = MissingWorkflowRoles(ctx, pool, app, revID); err != nil || len(notes) != 0 {
		t.Errorf("with both roles in the workspace: %q %v, want none", notes, err)
	}
}
