package gateway

// What the AI Advisor may do (stage 6, ACT-01, D25): per model, business role
// and action, set by the model's developer. The actions and their defaults
// are the SOW's (section 18); "configurable" ones are off until a developer
// sets them, and the two the platform prohibits stay off. A person holding
// several business roles gets the most cautious of theirs. Nothing here
// grants beyond the model's access rules: an action the policy allows is
// still made as the person, under their rights (stage 7 enforces it in the
// gateway, not in the Advisor).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Modes, from the most cautious.
const (
	policyOff       = "off"
	policyApproval  = "approval"
	policyLimited   = "limited"
	policyAutomatic = "automatic"
)

var policyCaution = map[string]int{policyOff: 3, policyApproval: 2, policyLimited: 1, policyAutomatic: 0}

// advisorAction is one action the Advisor may be allowed.
type advisorAction struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Default string `json:"default"`
	// Fixed: the platform prohibits it; no setting changes that.
	Fixed bool `json:"fixed"`
	// Limitable: "limited" makes sense for it (a number of values, a size of change).
	Limitable bool `json:"limitable"`
}

// advisorActions is the SOW's table (section 18), in its order.
var advisorActions = []advisorAction{
	{ID: "read_analyse", Name: "Read and analyse model data", Default: policyAutomatic},
	{ID: "run_forecasts", Name: "Run forecasts and optimisations", Default: policyAutomatic},
	{ID: "propose_plans", Name: "Propose actions and alternative plans", Default: policyAutomatic},
	{ID: "create_scenarios", Name: "Create forecasts and scenarios", Default: policyAutomatic},
	{ID: "save_proposed_values", Name: "Save proposed values into the grids set for them", Default: policyApproval, Limitable: true},
	{ID: "modify_official_data", Name: "Change official planning data", Default: policyApproval, Limitable: true},
	{ID: "create_tasks", Name: "Create tasks and assign people", Default: policyOff},
	{ID: "start_workflows", Name: "Start workflows", Default: policyOff},
	{ID: "approve_workflow_steps", Name: "Approve workflow steps", Default: policyOff, Fixed: true},
	{ID: "run_integrations", Name: "Run integrations", Default: policyApproval},
	{ID: "change_model_structure", Name: "Change the model's structure", Default: policyOff, Fixed: true},
}

func actionByID(id string) (advisorAction, bool) {
	for _, a := range advisorActions {
		if a.ID == id {
			return a, true
		}
	}
	return advisorAction{}, false
}

// policyLimits bound a "limited" action: within them it runs without asking,
// beyond them it waits for approval.
type policyLimits struct {
	MaxValues        *int     `json:"max_values,omitempty"`
	MaxChangePercent *float64 `json:"max_change_percent,omitempty"`
}

type policyRow struct {
	RoleID   string       `json:"role_id"`
	RoleName string       `json:"role_name"`
	Mode     string       `json:"mode"`
	Limits   policyLimits `json:"limits"`
}

// advisorPolicyFor is the mode (and limits) of action for userID in modelID:
// for each of their business roles, that role's setting, else the model's
// setting for every role, else the default; the most cautious of these. With
// no business role, the model's setting or the default.
func (h *handler) advisorPolicyFor(ctx context.Context, userID, modelID, actionID string) (string, policyLimits, error) {
	act, ok := actionByID(actionID)
	if !ok {
		return policyOff, policyLimits{}, fmt.Errorf("unknown action %q", actionID)
	}
	if act.Fixed {
		return policyOff, policyLimits{}, nil
	}
	rows, err := h.db.Query(ctx, `
		WITH mine AS (
		    SELECT brm.role_id FROM identity.business_role_member brm
		    JOIN identity.business_role br ON br.id = brm.role_id
		    JOIN core.model mo ON mo.id = $2::uuid JOIN core.application app ON app.id = mo.application_id
		    JOIN core.workspace ws ON ws.id = br.workspace_id
		    WHERE brm.user_id = $1::uuid
		      AND (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id)))
		SELECT COALESCE(r.mode, m.mode, ''), COALESCE(r.limits, m.limits, '{}')
		FROM (SELECT role_id FROM mine UNION ALL SELECT NULL WHERE NOT EXISTS (SELECT 1 FROM mine)) u
		LEFT JOIN service.action_policy r ON r.model_id = $2::uuid AND r.action = $3 AND r.role_id = u.role_id
		LEFT JOIN service.action_policy m ON m.model_id = $2::uuid AND m.action = $3 AND m.role_id IS NULL`, userID, modelID, actionID)
	if err != nil {
		return policyOff, policyLimits{}, err
	}
	defer rows.Close()
	mode, limits := "", policyLimits{}
	for rows.Next() {
		var m string
		var raw []byte
		if err := rows.Scan(&m, &raw); err != nil {
			return policyOff, policyLimits{}, err
		}
		if m == "" {
			m = act.Default
		}
		var l policyLimits
		_ = json.Unmarshal(raw, &l)
		if mode == "" || policyCaution[m] > policyCaution[mode] {
			mode, limits = m, l
		} else if m == policyLimited && mode == policyLimited {
			limits = tighter(limits, l)
		}
	}
	if err := rows.Err(); err != nil {
		return policyOff, policyLimits{}, err
	}
	if mode == "" {
		mode = act.Default
	}
	return mode, limits, nil
}

// tighter is the lower of two limits, each.
func tighter(a, b policyLimits) policyLimits {
	if b.MaxValues != nil && (a.MaxValues == nil || *b.MaxValues < *a.MaxValues) {
		a.MaxValues = b.MaxValues
	}
	if b.MaxChangePercent != nil && (a.MaxChangePercent == nil || *b.MaxChangePercent < *a.MaxChangePercent) {
		a.MaxChangePercent = b.MaxChangePercent
	}
	return a
}

// developerActionPolicy: GET or PUT /api/developer/action-policy?model_id=,
// the model's action policy, by its developer (ACT-01). PUT sets one action
// for one business role (role_id) or for every role (no role_id); mode ""
// removes the setting (back to the default).
func (h *handler) developerActionPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	if r.Method == http.MethodPut {
		var b struct {
			RoleID string       `json:"role_id"`
			Action string       `json:"action"`
			Mode   string       `json:"mode"`
			Limits policyLimits `json:"limits"`
		}
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := h.setActionPolicy(ctx, a, modelID, b.RoleID, b.Action, b.Mode, b.Limits, false); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}
	view, err := h.actionPolicyView(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, view)
}

// setActionPolicy sets what the Advisor may do for one action and business
// role (all roles: roleID ""), logged and audited; with checkOnly it only
// checks it (an AI Developer plan's check).
func (h *handler) setActionPolicy(ctx context.Context, a *actor, modelID, roleID, actionID, mode string, limits policyLimits, checkOnly bool) error {
	act, ok := actionByID(actionID)
	if !ok {
		return fmt.Errorf("unknown action %q", actionID)
	}
	if act.Fixed {
		return fmt.Errorf("%s is prohibited on this platform: no setting changes that", act.Name)
	}
	if mode != "" {
		if _, ok := policyCaution[mode]; !ok {
			return fmt.Errorf("mode is automatic, limited, approval or off")
		}
	}
	if mode == policyLimited {
		if !act.Limitable {
			return fmt.Errorf("%s has nothing to limit: choose automatic, approval or off", act.Name)
		}
		if limits.MaxValues == nil && limits.MaxChangePercent == nil {
			return errors.New("a limited action needs a limit: max_values, max_change_percent or both")
		}
		if (limits.MaxValues != nil && *limits.MaxValues < 1) || (limits.MaxChangePercent != nil && *limits.MaxChangePercent <= 0) {
			return errors.New("limits are above 0")
		}
	} else {
		limits = policyLimits{}
	}
	roleName := "every role"
	if roleID != "" {
		// A business role of the model's workspace (of its tenant's, for an
		// application of the whole tenant).
		if err := h.db.QueryRow(ctx, `
			SELECT br.name FROM identity.business_role br
			JOIN core.model m ON m.id = $2::uuid JOIN core.application app ON app.id = m.application_id
			JOIN core.workspace ws ON ws.id = br.workspace_id
			WHERE br.id = $1::uuid AND (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id))`,
			roleID, modelID).Scan(&roleName); err != nil {
			return errors.New("not a business role of this model's workspace")
		}
	}
	if checkOnly {
		return nil
	}
	var beforeMode string
	var beforeLimits []byte
	err := h.db.QueryRow(ctx, `SELECT mode, limits FROM service.action_policy
		WHERE model_id = $1::uuid AND action = $2 AND role_id IS NOT DISTINCT FROM NULLIF($3, '')::uuid`, modelID, actionID, roleID).Scan(&beforeMode, &beforeLimits)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if beforeLimits == nil {
		beforeLimits = []byte("{}")
	}
	afterLimits, _ := json.Marshal(limits)
	if mode == "" {
		if _, err := h.db.Exec(ctx, `DELETE FROM service.action_policy WHERE model_id = $1::uuid AND action = $2
			AND role_id IS NOT DISTINCT FROM NULLIF($3, '')::uuid`, modelID, actionID, roleID); err != nil {
			return err
		}
	} else if _, err := h.db.Exec(ctx, `INSERT INTO service.action_policy (model_id, role_id, action, mode, limits, updated_by, updated_by_name)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6::uuid, $7)
		ON CONFLICT (model_id, COALESCE(role_id, '00000000-0000-0000-0000-000000000000'::uuid), action)
		DO UPDATE SET mode = EXCLUDED.mode, limits = EXCLUDED.limits, updated_by = EXCLUDED.updated_by,
		              updated_by_name = EXCLUDED.updated_by_name, updated_at = now()`,
		modelID, roleID, actionID, mode, afterLimits, a.UserID, firstNonEmpty(a.Name, a.Email)); err != nil {
		return err
	}
	if _, err := h.db.Exec(ctx, `INSERT INTO service.action_policy_log (model_id, role_id, role_name, action, before_mode, after_mode,
			before_limits, after_limits, changed_by, changed_by_name)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7, $8, $9::uuid, $10)`,
		modelID, roleID, roleName, actionID, beforeMode, mode, beforeLimits, afterLimits, a.UserID, firstNonEmpty(a.Name, a.Email)); err != nil {
		return err
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventAdvisorActionPolicyChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "model", ResourceID: modelID,
		Metadata: map[string]string{"action": actionID, "role": roleName, "before": firstNonEmpty(beforeMode, "default"), "after": firstNonEmpty(mode, "default")},
	})
	return nil
}

// actionPolicyView is the actions with their defaults and settings, the
// model's business roles, and the changes made.
func (h *handler) actionPolicyView(ctx context.Context, modelID string) (map[string]any, error) {
	rows, err := h.db.Query(ctx, `SELECT p.action, COALESCE(p.role_id::text, ''), COALESCE(br.name, ''), p.mode, p.limits
		FROM service.action_policy p LEFT JOIN identity.business_role br ON br.id = p.role_id
		WHERE p.model_id = $1::uuid ORDER BY p.action, br.name NULLS FIRST`, modelID)
	if err != nil {
		return nil, err
	}
	set := map[string][]policyRow{}
	for rows.Next() {
		var action string
		var pr policyRow
		var raw []byte
		if err := rows.Scan(&action, &pr.RoleID, &pr.RoleName, &pr.Mode, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal(raw, &pr.Limits)
		set[action] = append(set[action], pr)
	}
	rows.Close()
	actions := []map[string]any{}
	for _, a := range advisorActions {
		list := set[a.ID]
		if list == nil {
			list = []policyRow{}
		}
		actions = append(actions, map[string]any{"id": a.ID, "name": a.Name, "default": a.Default, "fixed": a.Fixed,
			"limitable": a.Limitable, "settings": list})
	}
	roles := []map[string]string{}
	rrows, err := h.db.Query(ctx, `
		SELECT br.id::text, br.name FROM identity.business_role br
		JOIN core.model m ON m.id = $1::uuid JOIN core.application app ON app.id = m.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id)
		ORDER BY br.name`, modelID)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var id, name string
		if rrows.Scan(&id, &name) == nil {
			roles = append(roles, map[string]string{"id": id, "name": name})
		}
	}
	rrows.Close()
	log := []map[string]any{}
	lrows, err := h.db.Query(ctx, `SELECT action, role_name, before_mode, after_mode, before_limits, after_limits, changed_by_name,
		to_char(changed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM service.action_policy_log WHERE model_id = $1::uuid ORDER BY changed_at DESC, id DESC LIMIT 100`, modelID)
	if err != nil {
		return nil, err
	}
	for lrows.Next() {
		var action, role, before, after, by, at string
		var bl, al []byte
		if lrows.Scan(&action, &role, &before, &after, &bl, &al, &by, &at) == nil {
			log = append(log, map[string]any{"action": action, "role": role, "before": before, "after": after,
				"before_limits": json.RawMessage(bl), "after_limits": json.RawMessage(al), "by": by, "at": at})
		}
	}
	lrows.Close()
	return map[string]any{"actions": actions, "roles": roles, "changes": log,
		"modes": []string{policyAutomatic, policyLimited, policyApproval, policyOff}}, nil
}
