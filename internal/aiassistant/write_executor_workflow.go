package aiassistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/internal/workflow/assignee"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
)

// The write tools that bring the AI Developer level with the developer role
// for workflows and forms (programme item 5, 2026-09-16). Before these, the
// assistant could author a workflow definition but never wire it to fire
// (no automation rule), never assign a step to a role that did not exist
// yet, never delete what it had built, and never make a form's numbers
// reach the model (no form integration). Each tool mirrors the developer
// console's HTTP handler for the same action, minus what stays human-only:
// publishing a workflow, and firing one.

// applicationID resolves the executor's model to its application, which is
// what workflow definitions, rules and business roles are scoped by.
func (e *WriteExecutor) applicationID(ctx context.Context) (string, error) {
	var appID string
	if err := e.pool.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, e.modelID).Scan(&appID); err != nil {
		return "", fmt.Errorf("resolve application: %w", err)
	}
	return appID, nil
}

// workspaceID is the workspace a business role for this application belongs
// in, resolved the way the console's baWorkspaceModel does: the app's own
// workspace when it has one; otherwise (apps created since migration 030
// belong to a customer directly) a workspace of that customer — one the
// acting developer holds a role in, else the customer's oldest.
func (e *WriteExecutor) workspaceID(ctx context.Context) (string, error) {
	var appWS *string
	var customerID string
	if err := e.pool.QueryRow(ctx, `
		SELECT app.workspace_id::text, COALESCE(app.customer_id::text, ws.customer_id::text)
		FROM core.model m
		JOIN core.application app ON app.id = m.application_id
		LEFT JOIN core.workspace ws ON ws.id = app.workspace_id
		WHERE m.id = $1::uuid
	`, e.modelID).Scan(&appWS, &customerID); err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	if appWS != nil && *appWS != "" {
		return *appWS, nil
	}
	var wsID string
	if e.userID != "" {
		if err := e.pool.QueryRow(ctx, `
			SELECT ws.id::text FROM core.workspace ws
			JOIN identity.role_assignment ra ON ra.workspace_id = ws.id
			WHERE ws.customer_id = $1::uuid AND ra.user_id = $2::uuid
			ORDER BY ws.created_at LIMIT 1
		`, customerID, e.userID).Scan(&wsID); err == nil {
			return wsID, nil
		}
	}
	if err := e.pool.QueryRow(ctx, `
		SELECT id::text FROM core.workspace WHERE customer_id = $1::uuid ORDER BY created_at LIMIT 1
	`, customerID).Scan(&wsID); err != nil {
		return "", fmt.Errorf("no workspace found for this application's customer")
	}
	return wsID, nil
}

// validationNote renders workflow.ValidateDef's verdict for a tool result.
// The write is not refused on problems — the developer console saves an
// incomplete draft too and only Publish refuses — but the model is told, the
// same way the editor's Validate button tells a person.
func (e *WriteExecutor) validationNote(ctx context.Context, def *workflow.WorkflowDefFull) string {
	errs := append(workflow.ValidateDef(def), workflow.NewStoreOn(e.pool).CheckConditionNames(ctx, def)...)
	errs = append(errs, e.modelStepErrors(ctx, def.ID)...)
	if len(errs) == 0 {
		return "validation: OK — a developer can publish it"
	}
	return fmt.Sprintf("validation: %d issue(s) a developer would have to fix before publishing — %s", len(errs), strings.Join(errs, "; "))
}

// modelStepErrors is what is wrong with a workflow's "Run forecast" and
// "Run optimisation" steps against the model, as the designer's Validate
// and Publish find it (the CheckWorkflowSteps hook).
func (e *WriteExecutor) modelStepErrors(ctx context.Context, defID string) []string {
	if e.hooks.CheckWorkflowSteps == nil || defID == "" {
		return nil
	}
	return e.hooks.CheckWorkflowSteps(ctx, defID)
}

// ── delete_workflow_def ───────────────────────────────────────────────────────

func (e *WriteExecutor) deleteWorkflowDef(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		WorkflowDefID string `json:"workflow_def_id"`
	}
	perr := decodeParams(raw, &p)
	if isUnknownParam(perr) {
		return "", "", perr
	}
	if perr != nil || p.WorkflowDefID == "" {
		return "", "", fmt.Errorf("workflow_def_id is required")
	}
	id, err := resolveWorkflowDefRef(ctx, e.pool, e.modelID, e.revID, p.WorkflowDefID)
	if err != nil {
		return "", "", err
	}
	var name, status string
	_ = e.pool.QueryRow(ctx, `SELECT name, status FROM workflow.workflow_def WHERE id=$1::uuid`, id).Scan(&name, &status)
	// Same rule as the developer's DELETE: only a draft with no instances
	// goes; anything that has run is archived, never deleted.
	if err := workflow.NewStoreOn(e.pool).DeleteWorkflowDef(ctx, id); err != nil {
		if status != "" && status != "draft" {
			return "", "", fmt.Errorf("workflow '%s' is %s — only a draft can be deleted; a developer archives a published workflow from the Workflows tab", name, status)
		}
		return "", "", fmt.Errorf("delete workflow: %w", err)
	}
	return fmt.Sprintf("Workflow '%s' deleted", name), "", nil
}

// ── delete_form_def ───────────────────────────────────────────────────────────

func (e *WriteExecutor) deleteFormDef(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		FormID string `json:"form_id"`
	}
	perr := decodeParams(raw, &p)
	if isUnknownParam(perr) {
		return "", "", perr
	}
	if perr != nil || p.FormID == "" {
		return "", "", fmt.Errorf("form_id is required")
	}
	id, err := resolveFormDefRef(ctx, e.pool, e.modelID, e.revID, p.FormID)
	if err != nil {
		return "", "", err
	}
	var name string
	var records, integrations int
	_ = e.pool.QueryRow(ctx, `SELECT name FROM model.form_def WHERE id=$1::uuid`, id).Scan(&name)
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.form_record WHERE form_id=$1::uuid`, id).Scan(&records)
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM model.form_metric_mapping WHERE form_id=$1::uuid`, id).Scan(&integrations)
	// Its postings' values in a period a workflow locks stay there.
	if msg, err := recordpost.TableDeleteRefusal(ctx, e.pool, id); err != nil {
		return "", "", err
	} else if msg != "" {
		return "", "", errors.New(msg)
	}
	// Its posted totals go too; promoting the draft recalculates them.
	if _, err := crudapp.NewStoreOn(e.pool).DeleteForm(ctx, id); err != nil {
		return "", "", fmt.Errorf("delete form: %w", err)
	}
	note := ""
	if records > 0 || integrations > 0 {
		note = fmt.Sprintf(" (with %d saved record(s) and %d integration(s))", records, integrations)
	}
	return fmt.Sprintf("Form '%s' deleted%s", name, note), "", nil
}

// ── automation rules ──────────────────────────────────────────────────────────

type automationRuleParams struct {
	AutomationRuleID    string `json:"automation_rule_id"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	TriggerType         string `json:"trigger_type"`
	WorkflowDefID       string `json:"workflow_def_id"`
	WorkflowName        string `json:"workflow_name"`
	SourceFormID        string `json:"source_form_id"`
	SourceGridID        string `json:"source_grid_id"`
	SourceIntegrationID string `json:"source_integration_id"`
	Enabled             *bool  `json:"enabled"`
	CronExpr            string `json:"cron_expr"`
	Timezone            string `json:"timezone"`
	MisfirePolicy       string `json:"misfire_policy"`
	MaxRetries          int    `json:"max_retries"`
	RetryBackoffSeconds int    `json:"retry_backoff_seconds"`
	FiresOnImport       *bool  `json:"fires_on_import"`
	// WatchFields: a record_updated rule's fields (migration 199).
	WatchFields *[]string `json:"watch_fields"`
	// Action: what the rule does, "workflow" (default), "forecast",
	// "optimise" or "advisor", with that action's settings; TriggerConfig: a
	// kpi_threshold's or workflow_event's (docs/ADVISOR_FORECASTING_PLAN.md).
	Action        string          `json:"action"`
	Forecast      json.RawMessage `json:"forecast"`
	Optimisation  json.RawMessage `json:"optimisation"`
	Advisor       json.RawMessage `json:"advisor"`
	TriggerConfig json.RawMessage `json:"trigger_config"`
}

// ruleSettings is the settings p gives for action.
func ruleSettings(p automationRuleParams, action string) json.RawMessage {
	switch action {
	case workflow.RuleActionForecast:
		return p.Forecast
	case workflow.RuleActionOptimise:
		return p.Optimisation
	case workflow.RuleActionAdvisor:
		return p.Advisor
	}
	return nil
}

// given reports whether raw holds settings.
func given(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}"
}

// keepRuleAction keeps what a rule does and, when setTrigger, its
// trigger's settings, and that the developer confirming this plan saved it
// last: a forecast or investigation no person started runs as them.
func (e *WriteExecutor) keepRuleAction(ctx context.Context, ruleID, action string, settings, triggerConfig json.RawMessage, setTrigger bool) error {
	ws := workflow.NewStoreOn(e.pool)
	if err := ws.SetRuleAction(ctx, ruleID, action, settings); err != nil {
		return fmt.Errorf("set what the rule does: %w", err)
	}
	if setTrigger {
		if err := ws.SetRuleTrigger(ctx, ruleID, triggerConfig); err != nil {
			return err
		}
	}
	if e.userID != "" {
		if err := ws.SetRuleSavedBy(ctx, ruleID, e.userID); err != nil {
			return fmt.Errorf("set who saved the rule: %w", err)
		}
	}
	return nil
}

// ruleActionWords is what a rule does, in words.
var ruleActionWords = map[string]string{
	workflow.RuleActionForecast: "runs a forecast", workflow.RuleActionOptimise: "runs an optimisation",
	workflow.RuleActionAdvisor: "asks the AI Advisor to investigate",
}

// checkRule holds a rule's action and trigger settings to what the
// developer's rule routes accept (the CheckRule hook); a rule that starts a
// workflow on a trigger with no settings needs no check.
func (e *WriteExecutor) checkRule(ctx context.Context, trigger, action string, settings, config json.RawMessage) (json.RawMessage, error) {
	if action == "workflow" && !given(config) && trigger != "kpi_threshold" && trigger != "workflow_event" {
		return nil, nil
	}
	if e.hooks.CheckRule == nil {
		return nil, errors.New("this rule's settings are checked by the gateway, which is not here: make it in Developer › Triggers")
	}
	return e.hooks.CheckRule(ctx, e.revID, RuleCheck{TriggerType: trigger, Action: action, Settings: settings, TriggerConfig: config})
}

// importNote says, when the plan set it, whether a record rule also fires
// for the records a file import creates.
func importNote(firesOnImport *bool) string {
	switch {
	case firesOnImport == nil:
		return ""
	case *firesOnImport:
		return ", also for imported records"
	default:
		return ", not for records a file import creates"
	}
}

// ruleBinding resolves the workflow a rule fires. The rule is stored bound
// by NAME unless the definition is already published: the store refuses an
// id binding to an unpublished definition, and the assistant publishes one
// only by a publish_workflow_def step, usually later in the same plan. Binding by name is what the engine's own
// fireRule falls back to, scoped to the rule's revision, so the rule becomes
// live the moment the developer publishes — no second proposal needed.
func (e *WriteExecutor) ruleBinding(ctx context.Context, p automationRuleParams) (workflowName, workflowDefID, note string, err error) {
	ref := p.WorkflowDefID
	if ref == "" {
		ref = p.WorkflowName
	}
	if ref == "" {
		return "", "", "", fmt.Errorf("workflow_def_id or workflow_name is required — the rule must name the workflow it starts")
	}
	id, err := resolveWorkflowDefRef(ctx, e.pool, e.modelID, e.revID, ref)
	if err != nil {
		return "", "", "", err
	}
	var name, status string
	if err := e.pool.QueryRow(ctx, `SELECT name, status FROM workflow.workflow_def WHERE id=$1::uuid`, id).Scan(&name, &status); err != nil {
		return "", "", "", fmt.Errorf("workflow %s not found", ref)
	}
	if status == "published" {
		return name, id, "", nil
	}
	return name, "", fmt.Sprintf("bound to workflow '%s' by name; it fires once a developer publishes that workflow", name), nil
}

// ruleSources resolves and checks the source the trigger needs. An event
// rule with no source matches every form/grid/integration of the
// application — allowed, as it is in the console — but a source that is
// named must exist in this model.
func (e *WriteExecutor) ruleSources(ctx context.Context, p *automationRuleParams) error {
	if p.SourceFormID != "" {
		id, err := resolveFormDefRef(ctx, e.pool, e.modelID, e.revID, p.SourceFormID)
		if err != nil {
			return err
		}
		p.SourceFormID = id
	}
	if p.SourceGridID != "" {
		id, err := e.requireInModel(ctx, "grid", p.SourceGridID)
		if err != nil {
			return err
		}
		p.SourceGridID = id
	}
	if p.SourceIntegrationID != "" {
		var n int
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM model.integration WHERE id=$1::uuid AND model_id=$2::uuid`, p.SourceIntegrationID, e.modelID).Scan(&n); err != nil || n == 0 {
			return fmt.Errorf("integration %s not found in this model", p.SourceIntegrationID)
		}
	}
	switch p.TriggerType {
	case "schedule":
		if p.CronExpr == "" {
			return fmt.Errorf("a schedule rule needs cron_expr (5-field cron, e.g. \"0 9 * * 1\" for Mondays at 09:00)")
		}
	}
	return nil
}

func schedule(p automationRuleParams) *workflow.ScheduleConfig {
	if p.TriggerType != "schedule" && p.CronExpr == "" {
		return nil
	}
	return &workflow.ScheduleConfig{
		CronExpr: p.CronExpr, Timezone: p.Timezone, MisfirePolicy: p.MisfirePolicy,
		MaxRetries: p.MaxRetries, RetryBackoffSeconds: p.RetryBackoffSeconds,
	}
}

func (e *WriteExecutor) createAutomationRule(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p automationRuleParams
	if err := decodeParams(raw, &p); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if p.Name == "" {
		return "", "", fmt.Errorf("name is required")
	}
	if p.TriggerType == "" {
		p.TriggerType = "manual"
	}
	if !validTriggerTypes[p.TriggerType] {
		return "", "", fmt.Errorf("unknown trigger_type %q — use one of %s", p.TriggerType, triggerTypeList)
	}
	appID, err := e.applicationID(ctx)
	if err != nil {
		return "", "", err
	}
	action := p.Action
	if action == "" {
		action = "workflow"
	}
	if action != "workflow" && ruleActionWords[action] == "" {
		return "", "", fmt.Errorf("action is workflow, forecast, optimise or advisor, not %q", action)
	}
	var workflowName, workflowDefID, note string
	if action == "workflow" {
		if workflowName, workflowDefID, note, err = e.ruleBinding(ctx, p); err != nil {
			return "", "", err
		}
	} else if p.WorkflowDefID != "" || p.WorkflowName != "" {
		return "", "", fmt.Errorf("a rule that %s starts no workflow: leave workflow_name out", ruleActionWords[action])
	}
	if err := e.ruleSources(ctx, &p); err != nil {
		return "", "", err
	}
	settings, err := e.remapSettingsIDs(ctx, ruleSettings(p, action))
	if err != nil {
		return "", "", err
	}
	if p.TriggerConfig, err = e.remapSettingsIDs(ctx, p.TriggerConfig); err != nil {
		return "", "", err
	}
	triggerConfig, err := e.checkRule(ctx, p.TriggerType, action, settings, p.TriggerConfig)
	if err != nil {
		return "", "", err
	}
	if p.WatchFields != nil {
		form := p.SourceFormID
		if form == "" && p.AutomationRuleID != "" {
			_ = e.pool.QueryRow(ctx, `SELECT COALESCE(source_form_id::text,'') FROM workflow.automation_rule WHERE id = $1::uuid`, p.AutomationRuleID).Scan(&form)
		}
		if msg := crudapp.NewStoreOn(e.pool).WatchFieldsRefusal(ctx, p.TriggerType, form, *p.WatchFields); msg != "" {
			return "", "", errors.New(msg)
		}
	}
	rule, err := workflow.NewStoreOn(e.pool).CreateAutomationRuleScoped(ctx, appID, e.revID, p.Name, p.Description, p.TriggerType,
		workflowName, workflowDefID, p.SourceFormID, p.SourceGridID, p.SourceIntegrationID, schedule(p))
	if err != nil {
		return "", "", fmt.Errorf("create automation rule: %w", err)
	}
	if p.Enabled != nil && !*p.Enabled {
		if _, err := workflow.NewStoreOn(e.pool).UpdateAutomationRuleScoped(ctx, rule.ID, "", "", "", "", "", "", "", "", p.Enabled, nil); err != nil {
			return "", "", fmt.Errorf("disable automation rule: %w", err)
		}
	}
	if p.FiresOnImport != nil {
		if err := workflow.NewStoreOn(e.pool).SetRuleFiresOnImport(ctx, rule.ID, *p.FiresOnImport); err != nil {
			return "", "", fmt.Errorf("set fires_on_import: %w", err)
		}
	}
	if p.WatchFields != nil {
		if err := workflow.NewStoreOn(e.pool).SetRuleWatchFields(ctx, rule.ID, *p.WatchFields); err != nil {
			return "", "", fmt.Errorf("set watch_fields: %w", err)
		}
	}
	if err := e.keepRuleAction(ctx, rule.ID, action, settings, triggerConfig, given(triggerConfig)); err != nil {
		return "", "", err
	}
	if action != "workflow" {
		return fmt.Sprintf("Automation rule '%s' created (id: %s, trigger: %s, %s)", p.Name, rule.ID, p.TriggerType, ruleActionWords[action]), rule.ID, nil
	}
	msg := fmt.Sprintf("Automation rule '%s' created (id: %s, trigger: %s, starts workflow '%s'%s)", p.Name, rule.ID, p.TriggerType, workflowName, importNote(p.FiresOnImport))
	if note != "" {
		msg += " — " + note
	}
	return msg, rule.ID, nil
}

func (e *WriteExecutor) updateAutomationRule(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p automationRuleParams
	if err := decodeParams(raw, &p); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if p.AutomationRuleID == "" {
		return "", "", fmt.Errorf("automation_rule_id is required — call list_automation_rules for the id")
	}
	appID, err := e.applicationID(ctx)
	if err != nil {
		return "", "", err
	}
	var ruleAppID, ruleRevID, curTrigger string
	if err := e.pool.QueryRow(ctx, `
		SELECT application_id::text, COALESCE(revision_id::text,''), trigger_type::text
		FROM workflow.automation_rule WHERE id=$1::uuid
	`, p.AutomationRuleID).Scan(&ruleAppID, &ruleRevID, &curTrigger); err != nil {
		return "", "", fmt.Errorf("automation rule %s not found", p.AutomationRuleID)
	}
	if ruleAppID != appID {
		return "", "", fmt.Errorf("automation rule %s belongs to another application", p.AutomationRuleID)
	}
	if e.revID != "" && ruleRevID != "" && ruleRevID != e.revID {
		return "", "", fmt.Errorf("automation rule %s is not in the current working revision — call list_automation_rules for the copy in scope", p.AutomationRuleID)
	}
	if p.TriggerType != "" && !validTriggerTypes[p.TriggerType] {
		return "", "", fmt.Errorf("unknown trigger_type %q — use one of %s", p.TriggerType, triggerTypeList)
	}
	if p.TriggerType == "" {
		p.TriggerType = curTrigger
	}
	var workflowName, workflowDefID, note string
	if p.WorkflowDefID != "" || p.WorkflowName != "" {
		if workflowName, workflowDefID, note, err = e.ruleBinding(ctx, p); err != nil {
			return "", "", err
		}
	}
	if err := e.ruleSources(ctx, &p); err != nil {
		return "", "", err
	}
	if p.WatchFields != nil {
		form := p.SourceFormID
		if form == "" && p.AutomationRuleID != "" {
			_ = e.pool.QueryRow(ctx, `SELECT COALESCE(source_form_id::text,'') FROM workflow.automation_rule WHERE id = $1::uuid`, p.AutomationRuleID).Scan(&form)
		}
		if msg := crudapp.NewStoreOn(e.pool).WatchFieldsRefusal(ctx, p.TriggerType, form, *p.WatchFields); msg != "" {
			return "", "", errors.New(msg)
		}
	}
	// What the rule does, and its trigger's settings: as they are unless
	// this update gives new ones, checked together.
	var curAction string
	var curSettings, curConfig []byte
	if err := e.pool.QueryRow(ctx, `
		SELECT action, COALESCE(CASE action WHEN 'forecast' THEN forecast WHEN 'optimise' THEN optimisation WHEN 'advisor' THEN advisor END, 'null'::jsonb),
		       COALESCE(trigger_config, '{}'::jsonb)
		FROM workflow.automation_rule WHERE id = $1::uuid`, p.AutomationRuleID).Scan(&curAction, &curSettings, &curConfig); err != nil {
		return "", "", fmt.Errorf("automation rule %s: %w", p.AutomationRuleID, err)
	}
	action := p.Action
	if action == "" {
		action = curAction
	}
	if action != "workflow" && ruleActionWords[action] == "" {
		return "", "", fmt.Errorf("action is workflow, forecast, optimise or advisor, not %q", action)
	}
	settings, err := e.remapSettingsIDs(ctx, ruleSettings(p, action))
	if err != nil {
		return "", "", err
	}
	if !given(settings) && action == curAction {
		settings = curSettings
	}
	if p.TriggerConfig, err = e.remapSettingsIDs(ctx, p.TriggerConfig); err != nil {
		return "", "", err
	}
	config := p.TriggerConfig
	if !given(config) && p.TriggerType == curTrigger {
		config = curConfig
	}
	actionChanged := action != curAction || given(ruleSettings(p, action))
	configChanged := given(p.TriggerConfig) || p.TriggerType != curTrigger
	var triggerConfig json.RawMessage
	if actionChanged || configChanged {
		if triggerConfig, err = e.checkRule(ctx, p.TriggerType, action, settings, config); err != nil {
			return "", "", err
		}
	}
	// The store treats an empty trigger_type as "unchanged", so only pass it
	// when the caller actually asked for a change.
	trigger := p.TriggerType
	if trigger == curTrigger {
		trigger = ""
	}
	rule, err := workflow.NewStoreOn(e.pool).UpdateAutomationRuleScoped(ctx, p.AutomationRuleID, p.Name, p.Description, trigger,
		workflowName, workflowDefID, p.SourceFormID, p.SourceGridID, p.SourceIntegrationID, p.Enabled, schedule(p))
	if err != nil {
		return "", "", fmt.Errorf("update automation rule: %w", err)
	}
	if p.FiresOnImport != nil {
		if err := workflow.NewStoreOn(e.pool).SetRuleFiresOnImport(ctx, rule.ID, *p.FiresOnImport); err != nil {
			return "", "", fmt.Errorf("set fires_on_import: %w", err)
		}
	}
	if p.WatchFields != nil {
		if err := workflow.NewStoreOn(e.pool).SetRuleWatchFields(ctx, rule.ID, *p.WatchFields); err != nil {
			return "", "", fmt.Errorf("set watch_fields: %w", err)
		}
	}
	if actionChanged || configChanged {
		if err := e.keepRuleAction(ctx, rule.ID, action, settings, triggerConfig, configChanged); err != nil {
			return "", "", err
		}
	}
	state := "enabled"
	if !rule.Enabled {
		state = "disabled"
	}
	if action != "workflow" {
		return fmt.Sprintf("Automation rule '%s' updated (trigger: %s, %s, %s)", rule.Name, rule.TriggerType, ruleActionWords[action], state), "", nil
	}
	msg := fmt.Sprintf("Automation rule '%s' updated (trigger: %s, starts workflow '%s', %s%s)", rule.Name, rule.TriggerType, rule.WorkflowName, state, importNote(p.FiresOnImport))
	if note != "" {
		msg += " — " + note
	}
	return msg, "", nil
}

func (e *WriteExecutor) deleteAutomationRule(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		AutomationRuleID string `json:"automation_rule_id"`
	}
	perr := decodeParams(raw, &p)
	if isUnknownParam(perr) {
		return "", "", perr
	}
	if perr != nil || p.AutomationRuleID == "" {
		return "", "", fmt.Errorf("automation_rule_id is required")
	}
	appID, err := e.applicationID(ctx)
	if err != nil {
		return "", "", err
	}
	var ruleAppID, name string
	if err := e.pool.QueryRow(ctx, `SELECT application_id::text, name FROM workflow.automation_rule WHERE id=$1::uuid`, p.AutomationRuleID).Scan(&ruleAppID, &name); err != nil {
		return "", "", fmt.Errorf("automation rule %s not found", p.AutomationRuleID)
	}
	if ruleAppID != appID {
		return "", "", fmt.Errorf("automation rule %s belongs to another application", p.AutomationRuleID)
	}
	if err := workflow.NewStoreOn(e.pool).DeleteAutomationRule(ctx, p.AutomationRuleID); err != nil {
		return "", "", fmt.Errorf("delete automation rule: %w", err)
	}
	return fmt.Sprintf("Automation rule '%s' deleted", name), "", nil
}

// ── create_business_role ──────────────────────────────────────────────────────

// A business role is what a workflow step is assigned to ("Finance Review")
// and what a notification step can address. The developer creates them from
// the Roles screen (the baOrDev guard); the assistant mirrors that. Members
// are a business admin's decision and stay out of reach here.
func (e *WriteExecutor) createBusinessRole(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		Name string `json:"name"`
	}
	perr := decodeParams(raw, &p)
	if isUnknownParam(perr) {
		return "", "", perr
	}
	if perr != nil || strings.TrimSpace(p.Name) == "" {
		return "", "", fmt.Errorf("name is required")
	}
	name := strings.TrimSpace(p.Name)
	if err := assignee.CheckBusinessRoleName(name); err != nil {
		return "", "", err
	}
	wsID, err := e.workspaceID(ctx)
	if err != nil {
		return "", "", err
	}
	var existing string
	if err := e.pool.QueryRow(ctx, `
		SELECT id::text FROM identity.business_role WHERE workspace_id=$1::uuid AND lower(name)=lower($2)
	`, wsID, name).Scan(&existing); err == nil {
		return fmt.Sprintf("Business role '%s' already exists (id: %s) — nothing to create", name, existing), existing, nil
	}
	var id string
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO identity.business_role (workspace_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
		wsID, name).Scan(&id); err != nil {
		return "", "", fmt.Errorf("create business role: %w", err)
	}
	return fmt.Sprintf("Business role '%s' created (id: %s, no members yet — a business admin adds people to it). Use the NAME '%s' in assignee_roles or as a notification recipient_role.", name, id, name), id, nil
}

// ── form integrations ─────────────────────────────────────────────────────────

type formIntegrationParams struct {
	FormIntegrationID string            `json:"form_integration_id"`
	FormID            string            `json:"form_id"`
	GridID            string            `json:"grid_id"`
	Name              string            `json:"name"`
	SourceField       string            `json:"source_field"`
	TargetMetricID    string            `json:"target_metric_id"`
	Aggregation       string            `json:"aggregation"`
	PostingStatuses   []string          `json:"posting_statuses"`
	DimensionMappings map[string]string `json:"dimension_mappings"`
	LivePosting       *bool             `json:"live_posting"`
	// RowFilter: the conditions a record meets to post (migration 161); nil
	// on an update keeps the one it has, [] removes it.
	RowFilter *[]crudapp.RowCondition `json:"row_filter"`
}

// rowFilter is p's row filter as stored ([] for none).
func (p formIntegrationParams) rowFilter() ([]crudapp.RowCondition, string) {
	if p.RowFilter == nil || len(*p.RowFilter) == 0 {
		return nil, "[]"
	}
	b, _ := json.Marshal(*p.RowFilter)
	return *p.RowFilter, string(b)
}

// checkIntegrationFields confirms the fields the mapping reads actually exist
// on the form, and resolves every dimension in dimension_mappings into the
// working revision. The console's pickers make these mistakes impossible;
// a model typing names can make all of them.
func (e *WriteExecutor) checkIntegrationFields(ctx context.Context, formID string, p *formIntegrationParams) error {
	form, err := crudapp.NewStoreOn(e.pool).GetForm(ctx, formID)
	if err != nil {
		return fmt.Errorf("load form: %w", err)
	}
	fields := map[string]bool{}
	for _, f := range form.Fields {
		fields[f.Name] = true
	}
	if p.SourceField != "" && !fields[p.SourceField] {
		return fmt.Errorf("form '%s' has no field %q — source_field must be one of its field names", form.Name, p.SourceField)
	}
	resolved := map[string]string{}
	for dimRef, fieldName := range p.DimensionMappings {
		dimID, err := e.requireInModel(ctx, "dimension", dimRef)
		if err != nil {
			return fmt.Errorf("dimension_mappings key %q: %w", dimRef, err)
		}
		if !fields[fieldName] {
			return fmt.Errorf("dimension_mappings maps dimension %q to field %q, which form '%s' does not have", dimRef, fieldName, form.Name)
		}
		resolved[dimID] = fieldName
	}
	p.DimensionMappings = resolved
	return nil
}

func (e *WriteExecutor) createFormIntegration(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p formIntegrationParams
	if err := decodeParams(raw, &p); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if p.FormID == "" || p.Name == "" || p.SourceField == "" || p.TargetMetricID == "" {
		return "", "", fmt.Errorf("form_id, name, source_field and target_metric_id are required")
	}
	formID, err := resolveFormDefRef(ctx, e.pool, e.modelID, e.revID, p.FormID)
	if err != nil {
		return "", "", err
	}
	metricID, err := e.requireInModel(ctx, "metric", p.TargetMetricID)
	if err != nil {
		return "", "", err
	}
	if p.GridID != "" {
		if p.GridID, err = e.requireInModel(ctx, "grid", p.GridID); err != nil {
			return "", "", err
		}
	}
	if p.DimensionMappings == nil {
		p.DimensionMappings = map[string]string{}
	}
	if err := e.checkIntegrationFields(ctx, formID, &p); err != nil {
		return "", "", err
	}
	filter, filterJSON := p.rowFilter()
	p.Aggregation = crudapp.MappingAggregation(ctx, e.pool, metricID, p.Aggregation)
	if err := crudapp.CheckMappingRefs(ctx, e.pool, e.modelID, e.revID, crudapp.MappingRefs{
		FormID: formID, GridID: p.GridID, TargetMetricID: metricID, SourceField: p.SourceField, DimensionMappings: p.DimensionMappings,
		RowFilter: filter, Aggregation: p.Aggregation,
	}); err != nil {
		return "", "", err
	}
	if len(p.PostingStatuses) == 0 {
		p.PostingStatuses = []string{"approved"}
	}
	live := true
	if p.LivePosting != nil {
		live = *p.LivePosting
	}
	dimJSON, _ := json.Marshal(p.DimensionMappings)
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO model.form_metric_mapping
		  (model_id, form_id, grid_id, name, source_field, target_metric_id, aggregation,
		   posting_statuses, dimension_mappings, live_posting, revision_id, row_filter)
		VALUES ($1::uuid, $2::uuid, NULLIF($3,'')::uuid, $4, $5, $6::uuid, $7, $8, $9, $10, NULLIF($11,'')::uuid, $12::jsonb)
		RETURNING id::text`,
		e.modelID, formID, p.GridID, p.Name, p.SourceField, metricID, p.Aggregation,
		p.PostingStatuses, dimJSON, live, e.revID, filterJSON,
	).Scan(&id); err != nil {
		return "", "", fmt.Errorf("create form integration: %w", err)
	}
	var metricName string
	_ = e.pool.QueryRow(ctx, `SELECT name FROM model.metric_def WHERE id=$1::uuid`, metricID).Scan(&metricName)
	only := ""
	if len(filter) > 0 {
		only = fmt.Sprintf(", only records meeting %d condition(s)", len(filter))
	}
	note, err := e.typedSetAsideNote(ctx, metricID, metricName)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Form integration '%s' created (id: %s): field '%s' posts to metric '%s' (%s) for records with status %s, %d dimension mapping(s)%s%s",
		p.Name, id, p.SourceField, metricName, p.Aggregation, strings.Join(p.PostingStatuses, "/"), len(p.DimensionMappings), only, note), id, nil
}

// typedSetAsideNote says how many typed values of metricID a mapping
// feeding it sets aside ("" for none): a metric records feed shows its
// records only (writeguard.FedMetricsCTE).
func (e *WriteExecutor) typedSetAsideNote(ctx context.Context, metricID, metricName string) (string, error) {
	n, err := writeguard.TypedSetAside(ctx, e.pool, e.revID, metricID)
	if err != nil || n == 0 {
		return "", err
	}
	return fmt.Sprintf(". %d typed value(s) of '%s' are set aside: it now shows its records only; Metrics > Clear values removes them", n, metricName), nil
}

// loadIntegration checks *id names a form integration of this model's
// working revision. An id of another revision of the model is taken as its
// copy here, by table and name, and *id is set to that copy: a session's
// first plan is checked against the working revision and runs in the draft
// copied from it at confirm time, so a posting named by the id it read was
// refused there (2026-11-07, "not in the current working revision").
func (e *WriteExecutor) loadIntegration(ctx context.Context, id *string) (formID, name string, err error) {
	var modelID, revID string
	if err := e.pool.QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text,''), form_id::text, name
		FROM model.form_metric_mapping WHERE id=$1::uuid
	`, *id).Scan(&modelID, &revID, &formID, &name); err != nil {
		return "", "", fmt.Errorf("form integration %s not found — call list_form_integrations for the id", *id)
	}
	if modelID != e.modelID {
		return "", "", fmt.Errorf("form integration %s belongs to another model", *id)
	}
	if e.revID != "" && revID != "" && revID != e.revID {
		var copyID, copyForm string
		if err := e.pool.QueryRow(ctx, `
			SELECT m2.id::text, m2.form_id::text
			FROM model.form_metric_mapping m2
			JOIN model.form_def f2 ON f2.id = m2.form_id
			JOIN model.form_def f1 ON f1.id = $1::uuid AND f1.name = f2.name
			WHERE m2.model_id = $2::uuid AND m2.revision_id = $3::uuid AND m2.name = $4`,
			formID, e.modelID, e.revID, name).Scan(&copyID, &copyForm); err != nil {
			return "", "", fmt.Errorf("form integration %s is not in the current working revision — call list_form_integrations for the copy in scope", *id)
		}
		*id, formID = copyID, copyForm
	}
	return formID, name, nil
}

func (e *WriteExecutor) updateFormIntegration(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p formIntegrationParams
	if err := decodeParams(raw, &p); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if p.FormIntegrationID == "" {
		return "", "", fmt.Errorf("form_integration_id is required")
	}
	formID, curName, err := e.loadIntegration(ctx, &p.FormIntegrationID)
	if err != nil {
		return "", "", err
	}
	// Partial update: the console's PATCH overwrites every column, so read
	// the row first and only replace what the caller supplied.
	var cur formIntegrationParams
	var dimRaw, filterRaw []byte
	var live bool
	if err := e.pool.QueryRow(ctx, `
		SELECT COALESCE(grid_id::text,''), name, source_field, target_metric_id::text, aggregation, posting_statuses, dimension_mappings, live_posting, row_filter
		FROM model.form_metric_mapping WHERE id=$1::uuid
	`, p.FormIntegrationID).Scan(&cur.GridID, &cur.Name, &cur.SourceField, &cur.TargetMetricID, &cur.Aggregation, &cur.PostingStatuses, &dimRaw, &live, &filterRaw); err != nil {
		return "", "", fmt.Errorf("load form integration: %w", err)
	}
	_ = json.Unmarshal(dimRaw, &cur.DimensionMappings)
	if p.RowFilter == nil {
		var kept []crudapp.RowCondition
		_ = json.Unmarshal(filterRaw, &kept)
		p.RowFilter = &kept
	}
	if p.Name == "" {
		p.Name = cur.Name
	}
	if p.SourceField == "" {
		p.SourceField = cur.SourceField
	}
	if p.TargetMetricID == "" {
		p.TargetMetricID = cur.TargetMetricID
	} else if p.TargetMetricID, err = e.requireInModel(ctx, "metric", p.TargetMetricID); err != nil {
		return "", "", err
	}
	if p.GridID == "" {
		p.GridID = cur.GridID
	} else if p.GridID, err = e.requireInModel(ctx, "grid", p.GridID); err != nil {
		return "", "", err
	}
	if p.Aggregation == "" {
		p.Aggregation = cur.Aggregation
	}
	if len(p.PostingStatuses) == 0 {
		p.PostingStatuses = cur.PostingStatuses
	}
	if p.DimensionMappings == nil {
		p.DimensionMappings = cur.DimensionMappings
	}
	if p.LivePosting == nil {
		p.LivePosting = &live
	}
	if err := e.checkIntegrationFields(ctx, formID, &p); err != nil {
		return "", "", err
	}
	filter, filterJSON := p.rowFilter()
	if err := crudapp.CheckMappingRefs(ctx, e.pool, e.modelID, e.revID, crudapp.MappingRefs{
		FormID: formID, GridID: p.GridID, TargetMetricID: p.TargetMetricID, SourceField: p.SourceField, DimensionMappings: p.DimensionMappings,
		RowFilter: filter, Aggregation: p.Aggregation,
	}); err != nil {
		return "", "", err
	}
	// A change that would move, add up again or withdraw values the
	// posting holds in a period a workflow locks waits for the period to be
	// reopened, as the console's.
	if msg, err := recordpost.MappingChangeRefusal(ctx, e.pool, p.FormIntegrationID, recordpost.MappingChange{
		TargetMetricID: p.TargetMetricID, SourceField: p.SourceField, Aggregation: p.Aggregation,
		PostingStatuses: p.PostingStatuses, DimensionMappings: p.DimensionMappings, RowFilter: filter, Live: *p.LivePosting,
	}); err != nil {
		return "", "", err
	} else if msg != "" {
		return "", "", errors.New(msg)
	}
	dimJSON, _ := json.Marshal(p.DimensionMappings)
	if _, err := e.pool.Exec(ctx, `
		UPDATE model.form_metric_mapping SET
		  grid_id=NULLIF($2,'')::uuid, name=$3, source_field=$4, target_metric_id=$5::uuid, aggregation=$6,
		  posting_statuses=$7, dimension_mappings=$8, live_posting=$9, row_filter=$10::jsonb
		WHERE id=$1::uuid`,
		p.FormIntegrationID, p.GridID, p.Name, p.SourceField, p.TargetMetricID, p.Aggregation,
		p.PostingStatuses, dimJSON, *p.LivePosting, filterJSON,
	); err != nil {
		return "", "", fmt.Errorf("update form integration: %w", err)
	}
	msg := fmt.Sprintf("Form integration '%s' updated", p.Name)
	if p.Name != curName {
		msg += fmt.Sprintf(" (renamed from '%s')", curName)
	}
	if p.TargetMetricID != cur.TargetMetricID {
		// The old metric's posted values go, as on the console's retarget:
		// the re-post writes only the new metric's, and they stayed in the
		// old one with nothing to take them out (2026-11-14).
		if _, err := crudapp.NewStoreOn(e.pool).DeleteMappingPostings(ctx, []string{p.FormIntegrationID}, p.TargetMetricID); err != nil {
			return "", "", fmt.Errorf("withdraw the old metric's postings: %w", err)
		}
		var metricName string
		_ = e.pool.QueryRow(ctx, `SELECT name FROM model.metric_def WHERE id=$1::uuid`, p.TargetMetricID).Scan(&metricName)
		note, err := e.typedSetAsideNote(ctx, p.TargetMetricID, metricName)
		if err != nil {
			return "", "", err
		}
		msg += note
	}
	// The developer's update re-posts the form's records at once, so a
	// changed aggregation or status rule takes effect on what is already
	// saved, not only on the next submission.
	if e.hooks.PostFormIntegration != nil {
		if n, err := e.hooks.PostFormIntegration(ctx, p.FormIntegrationID); err != nil {
			msg += fmt.Sprintf("; re-posting its records failed: %v", err)
		} else {
			msg += fmt.Sprintf("; %d record(s) re-posted", n)
		}
	}
	return msg, "", nil
}

func (e *WriteExecutor) deleteFormIntegration(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		FormIntegrationID string `json:"form_integration_id"`
	}
	perr := decodeParams(raw, &p)
	if isUnknownParam(perr) {
		return "", "", perr
	}
	if perr != nil || p.FormIntegrationID == "" {
		return "", "", fmt.Errorf("form_integration_id is required")
	}
	_, name, err := e.loadIntegration(ctx, &p.FormIntegrationID)
	if err != nil {
		return "", "", err
	}
	// Its values in a period a workflow locks stay there.
	if msg, err := recordpost.PostingDeleteRefusal(ctx, e.pool, p.FormIntegrationID); err != nil {
		return "", "", err
	} else if msg != "" {
		return "", "", errors.New(msg)
	}
	// Its posted totals go too, as on the developer's delete; promoting the
	// draft recalculates them.
	if _, err := crudapp.NewStoreOn(e.pool).DeleteMappings(ctx, []string{p.FormIntegrationID}); err != nil {
		return "", "", fmt.Errorf("delete form integration: %w", err)
	}
	return fmt.Sprintf("Form integration '%s' deleted", name), "", nil
}
