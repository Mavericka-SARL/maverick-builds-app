package aiassistant

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The AI Developer's forecasting and AI Advisor settings (stage 9 of
// docs/ADVISOR_FORECASTING_PLAN.md): a forecast rule's, an optimisation's,
// a KPI threshold's, a Forecast or Optimisation widget's and a workflow's
// forecast steps name grids, metrics, dimensions and workflows by id. The
// model reads ids where it can; a revision copy has its own. They are
// mapped into the working revision before the gateway checks them.

// settingsIDRe finds the ids a piece of settings names.
var settingsIDRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// remapSettingsIDs maps every grid, metric, dimension and workflow a piece
// of settings names, from any revision of the model, to its counterpart in
// the working revision; an id of anything else (a business role) passes as
// given. One with no counterpart there is refused, as every other id is.
func (e *WriteExecutor) remapSettingsIDs(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if !given(raw) || e.revID == "" {
		return raw, nil
	}
	out := string(raw)
	seen := map[string]bool{}
	for _, id := range settingsIDRe.FindAllString(out, -1) {
		if seen[id] {
			continue
		}
		seen[id] = true
		var kind string
		if err := e.pool.QueryRow(ctx, `
			SELECT CASE WHEN EXISTS (SELECT 1 FROM model.grid_def WHERE id = $1::uuid) THEN 'grid'
			            WHEN EXISTS (SELECT 1 FROM model.metric_def WHERE id = $1::uuid) THEN 'metric'
			            WHEN EXISTS (SELECT 1 FROM model.dimension_def WHERE id = $1::uuid) THEN 'dimension'
			            WHEN EXISTS (SELECT 1 FROM workflow.workflow_def WHERE id = $1::uuid) THEN 'workflow'
			            ELSE '' END`, id).Scan(&kind); err != nil {
			return nil, err
		}
		var mapped string
		var err error
		switch kind {
		case "grid", "metric", "dimension":
			mapped, err = e.requireInModel(ctx, kind, id)
		case "workflow":
			mapped, err = resolveWorkflowDefRef(ctx, e.pool, e.modelID, e.revID, id)
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", kind, id, err)
		}
		if mapped != id {
			out = strings.ReplaceAll(out, id, mapped)
		}
	}
	return json.RawMessage(out), nil
}

// remapStepSettings maps the ids of a workflow's "Run forecast" and "Run
// optimisation" steps' settings into the working revision.
func (e *WriteExecutor) remapStepSettings(ctx context.Context, steps json.RawMessage) (json.RawMessage, error) {
	if !given(steps) {
		return steps, nil
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal(steps, &list) != nil {
		return steps, nil // the store refuses what is not a list of steps
	}
	changed := false
	for i, s := range list {
		var kind string
		_ = json.Unmarshal(s["type"], &kind)
		key := map[string]string{"forecast": "forecast", "optimise": "optimisation"}[kind]
		if key == "" || !given(s[key]) {
			continue
		}
		mapped, err := e.remapSettingsIDs(ctx, s[key])
		if err != nil {
			return nil, fmt.Errorf("step %d: %w", i+1, err)
		}
		if string(mapped) != string(s[key]) {
			list[i][key], changed = mapped, true
		}
	}
	if !changed {
		return steps, nil
	}
	return json.Marshal(list)
}

// The AI Advisor setup steps' params (stage 9, DEV-01): their keys are
// checked here, as every write step's are; their meaning by the gateway.
type advisorSettingsParams struct {
	ChatEnabled   *bool `json:"chat_enabled"`
	NotifyEnabled *bool `json:"notify_enabled"`
	Destinations  *[]struct {
		MetricID string              `json:"metric_id"`
		Members  map[string][]string `json:"members"`
	} `json:"destinations"`
}

type advisorPolicyParams struct {
	RoleID string `json:"role_id,omitempty"`
	Role   string `json:"role,omitempty"`
	Action string `json:"action"`
	Mode   string `json:"mode"`
	Limits *struct {
		MaxValues        *int     `json:"max_values,omitempty"`
		MaxChangePercent *float64 `json:"max_change_percent,omitempty"`
	} `json:"limits,omitempty"`
}

type forecastAlgorithmParams struct {
	MethodID      string `json:"method_id"`
	Enabled       *bool  `json:"enabled"`
	PinnedVersion string `json:"pinned_version,omitempty"`
}

// setAdvisor runs an AI Advisor setup step through the SetAdvisor hook,
// with its params as checked here.
func (e *WriteExecutor) setAdvisor(ctx context.Context, tool string, raw json.RawMessage) (string, string, error) {
	var p any
	switch tool {
	case "set_advisor_settings":
		p = &advisorSettingsParams{}
	case "set_advisor_policy":
		p = &advisorPolicyParams{}
	default:
		p = &forecastAlgorithmParams{}
	}
	if err := decodeParams(raw, p); err != nil {
		return "", "", err
	}
	if e.hooks.SetAdvisor == nil {
		return "", "", fmt.Errorf("the AI Advisor's setup is set through the gateway, which is not here: use Developer › AI Advisor")
	}
	clean, err := json.Marshal(p)
	if err != nil {
		return "", "", err
	}
	msg, err := e.hooks.SetAdvisor(ctx, tool, clean)
	return msg, "", err
}
