package modeltransfer

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// MissingWorkflowRoles says which business roles the workflows of an
// imported revision name — a step's assignees, a notification's recipient
// role, who may start or reopen a run — that the application's workspace
// does not have (O188). A package carries the steps, not the roles, which
// belong to the workspace: a run then reached a step nobody could act on,
// and nothing had said so. A platform role (developer, business_user …) is
// always there; a tenant-level application (no workspace) matches the roles
// of any workspace of its tenant, as a step's assignee does. One line per
// workflow, naming the missing roles and where to create them.
func MissingWorkflowRoles(ctx context.Context, q Queryer, applicationID, revisionID string) ([]string, error) {
	rows, err := q.Query(ctx, `
		WITH named AS (
			SELECT wd.name AS workflow, btrim(r.role) AS role
			FROM workflow.workflow_def wd
			CROSS JOIN LATERAL (
				SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(s->'assignee_roles') = 'array' THEN s->'assignee_roles' ELSE '[]'::jsonb END)
				FROM jsonb_array_elements(CASE WHEN jsonb_typeof(wd.steps) = 'array' THEN wd.steps ELSE '[]'::jsonb END) s
				UNION ALL
				SELECT s->'notification'->>'recipient_role'
				FROM jsonb_array_elements(CASE WHEN jsonb_typeof(wd.steps) = 'array' THEN wd.steps ELSE '[]'::jsonb END) s
				WHERE s->'notification'->>'recipient_type' = 'role'
				UNION ALL
				SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(wd.start_roles) = 'array' THEN wd.start_roles ELSE '[]'::jsonb END)
				UNION ALL
				SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(wd.reopen_roles) = 'array' THEN wd.reopen_roles ELSE '[]'::jsonb END)
			) r(role)
			WHERE wd.revision_id = $2::uuid AND btrim(COALESCE(r.role, '')) <> ''
		),
		known AS (
			SELECT lower(unnest(enum_range(NULL::identity.user_role))::text) AS role
			UNION
			SELECT lower(br.name) FROM identity.business_role br
			JOIN core.application a ON a.id = $1::uuid
			WHERE br.workspace_id = a.workspace_id
			   OR (a.workspace_id IS NULL AND br.workspace_id IN (SELECT w.id FROM core.workspace w WHERE w.customer_id = a.customer_id))
		)
		SELECT DISTINCT n.workflow, n.role FROM named n
		WHERE lower(n.role) NOT IN (SELECT role FROM known)
		ORDER BY 1, 2`, applicationID, revisionID)
	if err != nil {
		return nil, fmt.Errorf("read the roles the workflows name: %w", err)
	}
	defer rows.Close()
	byWorkflow := map[string][]string{}
	for rows.Next() {
		var wf, role string
		if err := rows.Scan(&wf, &role); err != nil {
			return nil, err
		}
		byWorkflow[wf] = append(byWorkflow[wf], role)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(byWorkflow))
	for wf := range byWorkflow {
		names = append(names, wf)
	}
	sort.Strings(names)
	var notes []string
	for _, wf := range names {
		notes = append(notes, fmt.Sprintf("workflow %q names roles this workspace does not have: %s. Create them in Business Admin › Roles and add people, or its steps wait with no one to act.",
			wf, strings.Join(byWorkflow[wf], ", ")))
	}
	return notes, nil
}
