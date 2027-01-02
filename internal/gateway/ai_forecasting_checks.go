package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
	"github.com/mavericks-engine/mavericks/internal/workflow"
)

// The AI Developer's forecasting and AI Advisor parts (stage 9 of
// docs/ADVISOR_FORECASTING_PLAN.md): a rule that runs a forecast or an
// optimisation or asks the AI Advisor to investigate, the triggers with
// settings, Forecast and Optimisation widgets, and workflow steps that run a
// forecast or an optimisation are held to the same checks as the developer's
// own routes, through the write executor's hooks.

// aiCheckRule checks a rule's trigger settings and action settings as the
// developer's rule routes do, and returns the trigger settings as kept.
func (h *handler) aiCheckRule(ctx context.Context, modelID, revisionID string, rc aiassistant.RuleCheck) (json.RawMessage, error) {
	appID, err := h.appIDFromModelID(ctx, modelID)
	if err != nil {
		return nil, err
	}
	triggerConfig, err := h.checkTriggerConfig(ctx, revisionID, rc.TriggerType, rc.TriggerConfig)
	if err != nil {
		return nil, err
	}
	switch rc.Action {
	case workflow.RuleActionAdvisor:
		if _, err := h.checkAdvisorRuleSettings(ctx, appID, rc.Settings); err != nil {
			return nil, err
		}
	case workflow.RuleActionForecast, workflow.RuleActionOptimise:
		if msg := forecastRuleRefusal(rc.TriggerType); msg != "" {
			return nil, errors.New(msg)
		}
		if rc.Action == workflow.RuleActionForecast {
			if _, _, err := h.checkForecastDef(ctx, appID, revisionID, rc.Settings); err != nil {
				return nil, err
			}
		} else if _, _, err := h.checkOptimisationDef(ctx, appID, revisionID, rc.Settings); err != nil {
			return nil, err
		}
	}
	return triggerConfig, nil
}

// aiCheckWidget checks a Forecast or Optimisation widget's settings against
// its grid, as the dashboard designer's save does.
func (h *handler) aiCheckWidget(ctx context.Context, widgetType, gridID string, props json.RawMessage) error {
	switch widgetType {
	case "forecast":
		return h.checkForecastWidget(ctx, gridID, props)
	case "optimisation":
		return h.checkOptimisationWidget(ctx, gridID, props)
	}
	return nil
}

// aiCheckWorkflowSteps is what is wrong with a workflow's forecast and
// optimisation steps against the model, as Validate and Publish find it.
func (h *handler) aiCheckWorkflowSteps(ctx context.Context, defID string) []string {
	def, err := workflow.NewStoreOn(h.db.For(ctx)).GetWorkflowDefFull(ctx, defID)
	if err != nil {
		return nil
	}
	return h.checkWorkflowForecastSteps(ctx, def)
}

// idsInText finds the ids a piece of settings names.
var idsInText = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// madeInPlan reports whether any of ids names a grid, metric, dimension,
// revision, workflow or role a proposal's check made in its transaction:
// the gateway's checks read outside it and cannot see such a thing yet, so
// they run when the proposal is confirmed instead.
func (h *handler) madeInPlan(ctx context.Context, tx pgx.Tx, ids []string) bool {
	const q = `SELECT EXISTS (SELECT 1 FROM model.grid_def WHERE id = $1::uuid) OR EXISTS (SELECT 1 FROM model.metric_def WHERE id = $1::uuid)
		OR EXISTS (SELECT 1 FROM model.dimension_def WHERE id = $1::uuid) OR EXISTS (SELECT 1 FROM model.revision WHERE id = $1::uuid)
		OR EXISTS (SELECT 1 FROM workflow.workflow_def WHERE id = $1::uuid) OR EXISTS (SELECT 1 FROM identity.business_role WHERE id = $1::uuid)`
	for _, id := range ids {
		var inPlan, outside bool
		if tx.QueryRow(ctx, q, id).Scan(&inPlan) != nil || !inPlan {
			continue
		}
		if h.db.For(ctx).QueryRow(ctx, q, id).Scan(&outside) == nil && !outside {
			return true
		}
	}
	return false
}

// dryRunModelChecks are the hooks above for a proposal's check, run on tx:
// each runs unless what it checks names something this proposal makes.
func (h *handler) dryRunModelChecks(tx pgx.Tx, modelID string) (
	func(context.Context, string, aiassistant.RuleCheck) (json.RawMessage, error),
	func(context.Context, string, string, json.RawMessage) error,
	func(context.Context, string) []string,
) {
	rule := func(ctx context.Context, revisionID string, rc aiassistant.RuleCheck) (json.RawMessage, error) {
		ids := append(idsInText.FindAllString(string(rc.Settings)+string(rc.TriggerConfig), -1), revisionID)
		if h.madeInPlan(ctx, tx, ids) {
			return rc.TriggerConfig, nil
		}
		return h.aiCheckRule(ctx, modelID, revisionID, rc)
	}
	widget := func(ctx context.Context, widgetType, gridID string, props json.RawMessage) error {
		if h.madeInPlan(ctx, tx, append(idsInText.FindAllString(string(props), -1), gridID)) {
			return nil
		}
		return h.aiCheckWidget(ctx, widgetType, gridID, props)
	}
	steps := func(ctx context.Context, defID string) []string {
		var raw []byte
		_ = tx.QueryRow(ctx, `SELECT COALESCE(steps::text, '') || COALESCE(revision_id::text, '') FROM workflow.workflow_def WHERE id = $1::uuid`, defID).Scan(&raw)
		if h.madeInPlan(ctx, tx, append(idsInText.FindAllString(string(raw), -1), defID)) {
			return nil
		}
		return h.aiCheckWorkflowSteps(ctx, defID)
	}
	return rule, widget, steps
}
