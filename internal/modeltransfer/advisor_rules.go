package modeltransfer

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The AI Advisor's settings, its action policy among them, stay out of a
// model's package (D30 and D32 of the advisor plan): an imported model
// starts with the policy's defaults. An "advisor" rule is a rule, and
// travels with the model's other rules, its business roles by name.

// exportAdvisorRule is an "advisor" rule's settings as a package carries
// them: the business roles it is for by name, not by this workspace's ids.
func exportAdvisorRule(ctx context.Context, q Queryer, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return raw, nil
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		return raw, nil
	}
	ids, _ := s["role_ids"].([]any)
	names := []string{}
	for _, id := range ids {
		var name string
		if err := q.QueryRow(ctx, `SELECT name FROM identity.business_role WHERE id::text = $1`, fmt.Sprint(id)).Scan(&name); err == nil {
			names = append(names, name)
		}
	}
	delete(s, "role_ids")
	s["roles"] = names
	return json.Marshal(s)
}

// importAdvisorRule gives an imported "advisor" rule the ids of the roles of
// the application's workspace with the names it carries; a name the
// workspace lacks is left out and returned.
func importAdvisorRule(ctx context.Context, q Queryer, applicationID string, raw json.RawMessage) (json.RawMessage, []string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return raw, nil, nil
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		return raw, nil, nil
	}
	names, _ := s["roles"].([]any)
	ids := []string{}
	var missing []string
	for _, n := range names {
		var id string
		err := q.QueryRow(ctx, `
			SELECT br.id::text FROM identity.business_role br
			JOIN core.application a ON a.id = $1::uuid
			WHERE lower(br.name) = lower($2)
			  AND (br.workspace_id = a.workspace_id
			       OR (a.workspace_id IS NULL AND br.workspace_id IN (SELECT w.id FROM core.workspace w WHERE w.customer_id = a.customer_id)))
			ORDER BY br.created_at LIMIT 1`, applicationID, fmt.Sprint(n)).Scan(&id)
		if err == pgx.ErrNoRows {
			missing = append(missing, fmt.Sprint(n))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
	}
	delete(s, "roles")
	s["role_ids"] = ids
	out, err := json.Marshal(s)
	return out, missing, err
}
