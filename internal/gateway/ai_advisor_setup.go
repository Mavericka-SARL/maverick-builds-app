package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/services"
)

// The AI Developer drafts the AI Advisor's setup of a model (stage 9 of
// docs/ADVISOR_FORECASTING_PLAN.md, DEV-01; QAL-01's developer part): it
// reads the setup and how it has done (describe_advisor_setup), and proposes
// changes in a plan the developer confirms — investigation rules and
// triggers (9c), the chat and notification switches and destinations, what
// the Advisor may do per business role, and the Library's algorithms.
// Nothing changes before the developer confirms; each change goes through
// the code the developer's own screens run, and is audited as theirs.

// aiSetAdvisor runs one AI Advisor setup step of a confirmed plan; with
// checkOnly, it only checks it (the plan's check).
func (h *handler) aiSetAdvisor(ctx context.Context, modelID, userID, tool string, raw json.RawMessage, checkOnly bool) (string, error) {
	a, err := h.actorByUserID(ctx, userID)
	if err != nil || a == nil {
		return "", errors.New("the developer confirming this plan is not known here")
	}
	strict := func(v any) error {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
		return nil
	}
	switch tool {
	case "set_advisor_settings":
		var b advisorSettingsChange
		if err := strict(&b); err != nil {
			return "", err
		}
		if b.ChatEnabled == nil && b.NotifyEnabled == nil && b.Destinations == nil {
			return "", errors.New("say what changes: chat_enabled, notify_enabled or destinations")
		}
		var parts []string
		if b.Destinations != nil {
			// Named in any revision: kept as the live revision's, by lineage.
			raw, _ := json.Marshal(*b.Destinations)
			var live []advisorDestination
			_ = json.Unmarshal(h.destinationsInLive(ctx, modelID, raw), &live)
			if live == nil {
				live = []advisorDestination{}
			}
			b.Destinations = &live
			parts = append(parts, fmt.Sprintf("%d destination(s) for proposed values", len(live)))
		}
		if b.ChatEnabled != nil {
			parts = append(parts, "chat "+onOff(*b.ChatEnabled))
		}
		if b.NotifyEnabled != nil {
			parts = append(parts, "notifications "+onOff(*b.NotifyEnabled))
		}
		if err := h.saveAdvisorSettings(ctx, a, modelID, b, checkOnly); err != nil {
			return "", err
		}
		return "AI Advisor settings: " + strings.Join(parts, ", "), nil
	case "set_advisor_policy":
		var b struct {
			RoleID string       `json:"role_id"`
			Role   string       `json:"role"`
			Action string       `json:"action"`
			Mode   string       `json:"mode"`
			Limits policyLimits `json:"limits"`
		}
		if err := strict(&b); err != nil {
			return "", err
		}
		roleID, roleName := b.RoleID, "every role"
		if roleID == "" && b.Role != "" {
			if err := h.db.QueryRow(ctx, `
				SELECT br.id::text FROM identity.business_role br
				JOIN core.model m ON m.id = $2::uuid JOIN core.application app ON app.id = m.application_id
				JOIN core.workspace ws ON ws.id = br.workspace_id
				WHERE lower(br.name) = lower($1) AND (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id))
				LIMIT 1`, b.Role, modelID).Scan(&roleID); err != nil {
				return "", fmt.Errorf("%q is not a business role of this model's workspace", b.Role)
			}
		}
		if roleID != "" {
			roleName = cmpOr(b.Role, "the role")
		}
		if err := h.setActionPolicy(ctx, a, modelID, roleID, b.Action, b.Mode, b.Limits, checkOnly); err != nil {
			return "", err
		}
		name := b.Action
		if act, ok := actionByID(b.Action); ok {
			name = act.Name
		}
		return fmt.Sprintf("What the AI Advisor may do: %s, for %s: %s", name, roleName, cmpOr(b.Mode, "back to the default")), nil
	case "set_forecast_algorithm":
		var b struct {
			MethodID      string `json:"method_id"`
			Enabled       *bool  `json:"enabled"`
			PinnedVersion string `json:"pinned_version"`
		}
		if err := strict(&b); err != nil {
			return "", err
		}
		if b.Enabled == nil {
			return "", errors.New("enabled is required: true or false")
		}
		if _, err := h.setForecastMethod(ctx, a, modelID, b.MethodID, *b.Enabled, b.PinnedVersion, checkOnly); err != nil {
			return "", err
		}
		msg := fmt.Sprintf("Algorithm %s: %s in this model", b.MethodID, onOff(*b.Enabled))
		if b.PinnedVersion != "" {
			msg += ", pinned at " + b.PinnedVersion
		}
		return msg, nil
	}
	return "", fmt.Errorf("unknown AI Advisor setup step %q", tool)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// aiAdvisorSetup describes a model's AI Advisor setup for the AI Developer,
// with how it has done lately: what its investigation rules found and what
// people did with it (counts only: what each person said stays theirs,
// MEM-02), and how often each algorithm was chosen and how accurate its
// backtests were (QAL-01).
func (h *handler) aiAdvisorSetup(ctx context.Context, modelID string) (string, error) {
	var b strings.Builder
	s, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "The AI Advisor in this model (settings of the model; investigation rules are in list_automation_rules):\n")
	fmt.Fprintf(&b, "- Chat: %s. Notifications: %s.\n", onOff(s.ChatEnabled), onOff(s.NotifyEnabled))
	var dests []advisorDestination
	_ = json.Unmarshal(s.Destinations, &dests)
	if len(dests) == 0 {
		b.WriteString("- Where proposed values may be saved: nowhere yet (every value it proposes counts as official data).\n")
	} else {
		b.WriteString("- Where proposed values may be saved:")
		for _, d := range dests {
			var name string
			_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, d.MetricID).Scan(&name)
			fmt.Fprintf(&b, " %s (id %s)", cmpOr(name, "a metric no longer here"), d.MetricID)
			for dim, codes := range d.Members {
				fmt.Fprintf(&b, " where %s is %s", dim, strings.Join(codes, ", "))
			}
			b.WriteString(";")
		}
		b.WriteString("\n")
	}

	view, err := h.actionPolicyView(ctx, modelID)
	if err != nil {
		return "", err
	}
	raw, _ := json.Marshal(view)
	var pv struct {
		Actions []struct {
			ID, Name, Default string
			Fixed             bool
			Settings          []struct {
				RoleName string `json:"role_name"`
				Mode     string `json:"mode"`
			}
		} `json:"actions"`
		Roles []struct{ ID, Name string } `json:"roles"`
	}
	_ = json.Unmarshal(raw, &pv)
	b.WriteString("- What it may do (set_advisor_policy; modes automatic | limited | approval | off):\n")
	for _, act := range pv.Actions {
		if act.Fixed {
			fmt.Fprintf(&b, "  - %s (%s): never, a platform rule\n", act.Name, act.ID)
			continue
		}
		line := fmt.Sprintf("  - %s (%s): %s", act.Name, act.ID, act.Default)
		for _, st := range act.Settings {
			line += fmt.Sprintf("; %s: %s", cmpOr(st.RoleName, "every role"), st.Mode)
		}
		b.WriteString(line + "\n")
	}

	b.WriteString("- Business roles (who investigation rules are for):\n")
	rows, err := h.db.Query(ctx, `
		SELECT br.id::text, br.name, COALESCE(br.description, ''), (SELECT count(*) FROM identity.business_role_member m WHERE m.role_id = br.id)
		FROM identity.business_role br
		JOIN core.model mo ON mo.id = $1::uuid JOIN core.application app ON app.id = mo.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id)
		ORDER BY br.name`, modelID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, name, desc string
		var people int
		if rows.Scan(&id, &name, &desc, &people) == nil {
			fmt.Fprintf(&b, "  - %s (id %s, %d people): %s\n", name, id, people, cmpOr(cutText(strings.ReplaceAll(desc, "\n", " "), 300), "no description"))
		}
	}
	rows.Close()

	// What investigations found in the last 90 days, by rule, and what
	// people did with it: counts only.
	b.WriteString("- Findings of the last 90 days, by rule (kept / acknowledged / dismissed / resolved / withdrawn / told):\n")
	rows, err = h.db.Query(ctx, `
		SELECT COALESCE(ar.name, 'a rule since removed'), count(*),
		       count(*) FILTER (WHERE i.status = 'acknowledged'), count(*) FILTER (WHERE i.status = 'dismissed'),
		       count(*) FILTER (WHERE i.status = 'resolved'), count(*) FILTER (WHERE i.status = 'withdrawn'),
		       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM service.advisor_notice n WHERE n.insight_id = i.id))
		FROM service.advisor_insight i LEFT JOIN workflow.automation_rule ar ON ar.id = i.rule_id
		WHERE i.model_id = $1::uuid AND i.source IN ('investigation', 'research') AND i.created_at > now() - interval '90 days'
		GROUP BY 1 ORDER BY 2 DESC`, modelID)
	if err != nil {
		return "", err
	}
	found := false
	for rows.Next() {
		var rule string
		var kept, ack, dis, res, wd, told int
		if rows.Scan(&rule, &kept, &ack, &dis, &res, &wd, &told) == nil {
			found = true
			fmt.Fprintf(&b, "  - %s: %d / %d / %d / %d / %d / %d\n", rule, kept, ack, dis, res, wd, told)
		}
	}
	rows.Close()
	if !found {
		b.WriteString("  - none yet\n")
	}
	var helpful, unhelpful, approved, rejected int
	_ = h.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE verdict = 'helpful'), count(*) FILTER (WHERE verdict = 'not_helpful'),
		       count(*) FILTER (WHERE verdict = 'approved'), count(*) FILTER (WHERE verdict = 'rejected')
		FROM service.advisor_feedback WHERE model_id = $1::uuid AND created_at > now() - interval '90 days'`, modelID).
		Scan(&helpful, &unhelpful, &approved, &rejected)
	fmt.Fprintf(&b, "- People's verdicts, last 90 days: answers helpful %d, not helpful %d; proposals approved %d, rejected %d.\n",
		helpful, unhelpful, approved, rejected)

	// The Library: each algorithm, on or off here, and how it did in the
	// forecasts of the last 90 days.
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return "", err
	}
	type usage struct {
		chosen, scored int
		wape           float64
	}
	used := map[string]usage{}
	rows, err = h.db.Query(ctx, `
		WITH s AS (
		    SELECT x->>'selected' AS selected, x->'scores' AS scores
		    FROM service.job j, jsonb_array_elements(COALESCE(j.result->'series', '[]'::jsonb)) x
		    WHERE j.model_id = $1::uuid AND j.kind = 'forecast' AND j.status = 'succeeded' AND j.finished_at > now() - interval '90 days')
		SELECT m.key, count(*) FILTER (WHERE s.selected = m.key), count(*), COALESCE(avg((m.value->>'wape')::float8), 0)
		FROM s, jsonb_each(COALESCE(s.scores, '{}'::jsonb)) m
		WHERE jsonb_typeof(m.value) = 'object' AND m.value ? 'wape'
		GROUP BY m.key`, modelID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id string
		var u usage
		if rows.Scan(&id, &u.chosen, &u.scored, &u.wape) == nil {
			used[id] = u
		}
	}
	rows.Close()
	type entry struct{ ID, Name, Category string }
	var methods []entry
	if h.services != nil {
		if cats, err := h.services.presence.Catalogues(ctx, services.Forecasting); err == nil && len(cats) > 0 {
			var c struct {
				Methods []entry `json:"methods"`
			}
			_ = json.Unmarshal(h.withRemote(ctx, modelID, services.Merged(cats)), &c)
			methods = c.Methods
		}
	}
	sort.Slice(methods, func(i, j int) bool { return methods[i].ID < methods[j].ID })
	if len(methods) == 0 {
		b.WriteString("- Forecasting algorithms: forecasting is not running on this server now.\n")
	} else {
		b.WriteString("- Forecasting algorithms (set_forecast_algorithm), last 90 days (chosen for / backtested on combinations, mean backtest WAPE):\n")
		for _, m := range methods {
			st, ok := settings[m.ID]
			state := "on"
			if ok && !st.Enabled {
				state = "off"
			}
			if ok && st.PinnedVersion != "" {
				state += ", pinned at " + st.PinnedVersion
			}
			line := fmt.Sprintf("  - %s (%s, %s): %s", m.ID, cmpOr(m.Name, m.ID), m.Category, state)
			if u, ok := used[m.ID]; ok && u.scored > 0 {
				line += fmt.Sprintf("; chosen %d of %d, WAPE %.3f", u.chosen, u.scored, u.wape)
			}
			b.WriteString(line + "\n")
		}
	}
	return b.String(), nil
}
