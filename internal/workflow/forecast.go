package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/notification"
)

// Forecasts that automation starts (docs/ADVISOR_FORECASTING_PLAN.md, stage
// 4): an automation rule whose action is "forecast" (G3) and a workflow step
// of type "forecast" (G4, "Run forecast") ask the gateway for a forecast
// through the Forecasting Engine. When the forecast ends, the gateway saves
// it where the settings say, then finishes the rule's run
// (FinishForecastExecution) or moves the workflow on (FinishForecastStep).
// This package knows nothing of forecasting: the gateway registers
// SetForecastStarter when it starts, and a workflow without it fails its
// forecast steps saying the engine is not installed.

// stepTypeForecast is a "Run forecast" step. It has no proto value: steps are
// stored as JSON, and the type is read from there (workflowStepTypeFromJSON).
const stepTypeForecast = stepTypeJoin + 1

// stepTypeOptimise is a "Run optimisation" step, the same way (owner,
// 2026-12-30: optimisations run in triggers and workflows as forecasts do).
const stepTypeOptimise = stepTypeJoin + 2

// ForecastStart is what an automation asks the gateway to forecast.
type ForecastStart struct {
	ApplicationID string
	// RevisionID: the revision of the rule or workflow, whose grid the
	// settings name.
	RevisionID string
	// Forecast: the settings (the gateway's forecast definition).
	Forecast json.RawMessage
	// Kind: "" or "forecast" a forecast; "optimise" an optimisation, whose
	// settings are Optimisation (the gateway's optimisation definition).
	Kind         string
	Optimisation json.RawMessage
	// CausedBy: the person whose action started it (pressing a button,
	// importing, saving a grid, starting the workflow); "" or the
	// scheduler's user when no person did. SavedBy: the developer who last
	// saved the rule or workflow, whom a forecast no person started runs as.
	CausedBy, SavedBy string
	// Caller: how it was started (schedule, event, button, workflow).
	Caller           string
	RuleID, RuleName string
	// InstanceID and StepDefID: the "Run forecast" step, for a workflow's.
	InstanceID, StepDefID, StepName string
	// TestRun: a workflow's test run, whose forecast is not saved.
	TestRun bool
	// FromForecast: started, directly or through a workflow, by a finished
	// forecast or optimisation; its own end starts no forecast_finished or
	// optimisation_finished rules, so a chain cannot feed itself.
	FromForecast bool
	// IdempotencyKey: the same start asked again (a retry, a sweep after a
	// stop) gets the same job.
	IdempotencyKey string
}

// ForecastStarter starts a forecast in pool's database and returns its job.
type ForecastStarter func(ctx context.Context, pool *pgxpool.Pool, req ForecastStart) (jobID string, err error)

var forecastStarter atomic.Value // ForecastStarter

// SetForecastStarter registers the gateway's forecast starter.
func SetForecastStarter(f ForecastStarter) { forecastStarter.Store(f) }

// ErrForecastingUnavailable: this gateway cannot start forecasts.
var ErrForecastingUnavailable = errors.New("forecasting is not installed on this server")

func startForecast(ctx context.Context, pool *pgxpool.Pool, req ForecastStart) (string, error) {
	f, _ := forecastStarter.Load().(ForecastStarter)
	if f == nil || pool == nil {
		return "", ErrForecastingUnavailable
	}
	return f(ctx, pool, req)
}

// RuleActionForecast is a rule that runs a forecast instead of a workflow;
// RuleActionOptimise, one that runs an optimisation.
const (
	RuleActionForecast = "forecast"
	RuleActionOptimise = "optimise"
)

// finishedTriggers are the triggers a finished forecast or optimisation
// fires: a rule on one never starts another job of its own (it would feed
// itself).
var finishedTriggers = map[string]bool{"forecast_finished": true, "optimisation_finished": true}

// fireForecastRule starts a forecast rule's forecast; the rule's run ends
// when the forecast does.
func (s *Store) fireForecastRule(ctx context.Context, rule AutomationRule, causedBy, caller, key string, payload map[string]string) (string, error) {
	req := ForecastStart{ApplicationID: rule.ApplicationID, RevisionID: rule.RevisionID,
		CausedBy: causedBy, SavedBy: rule.SavedBy, Caller: caller, RuleID: rule.ID, RuleName: rule.Name, IdempotencyKey: key}
	if rule.Action == RuleActionOptimise {
		if len(rule.Optimisation) == 0 || string(rule.Optimisation) == "null" {
			return "", fmt.Errorf("the rule %q runs an optimisation but has no optimisation settings", rule.Name)
		}
		req.Kind, req.Optimisation = "optimise", rule.Optimisation
	} else {
		if len(rule.Forecast) == 0 || string(rule.Forecast) == "null" {
			return "", fmt.Errorf("the rule %q runs a forecast but has no forecast settings", rule.Name)
		}
		req.Forecast = rule.Forecast
	}
	_, fromForecast := payload["forecast_job"]
	_, fromOptimisation := payload["optimisation_job"]
	req.FromForecast = fromForecast || fromOptimisation || finishedTriggers[rule.TriggerType]
	return startForecast(ctx, s.pool, req)
}

// FinishForecastExecution ends the rule runs that wait for forecast job
// jobID: completed when it succeeded, failed with why otherwise.
func (s *Store) FinishForecastExecution(ctx context.Context, jobID string, ok bool, why string) error {
	status := "completed"
	if !ok {
		status = "failed"
	}
	_, err := s.db.Exec(ctx, `
		UPDATE workflow.execution SET status = $2::workflow.execution_status, error = NULLIF($3, ''), completed_at = now()
		WHERE service_job_id = $1::uuid AND status = 'running'`, jobID, status, why)
	return err
}

// forecastStepRow is a "Run forecast" step of a running instance.
type forecastStepRow struct {
	instanceID, stepDefID, defID, appID, revisionID, startedBy, savedBy, sub string
	reworks                                                                  int
	testRun                                                                  bool
}

// startForecastStep starts the forecast of a step that has just become in
// progress. Reached inside a transaction (no pool), it is left for the
// gateway's sweep (StartWaitingForecastSteps), which starts it once the
// transaction is kept: a job started from inside one would outlive a
// rollback, and could end before its step was visible.
func (s *Store) startForecastStep(ctx context.Context, instanceID string, def *stepDefRouted) {
	if s.pool == nil {
		return
	}
	row, err := s.forecastStep(ctx, instanceID, def.ID)
	if err != nil {
		return // not in progress, or started already
	}
	s.startForecastStepRow(ctx, row, def)
}

func (s *Store) forecastStep(ctx context.Context, instanceID, stepDefID string) (forecastStepRow, error) {
	r := forecastStepRow{instanceID: instanceID, stepDefID: stepDefID}
	err := s.db.QueryRow(ctx, `
		SELECT wd.id::text, wd.application_id::text, COALESCE(wd.revision_id::text, ''), wi.started_by::text,
		       COALESCE(wd.updated_by::text, wd.created_by::text, ''), COALESCE(u.keycloak_sub, ''), st.rework_count, wi.test_run
		FROM workflow.workflow_step st
		JOIN workflow.workflow_instance wi ON wi.id = st.instance_id
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		LEFT JOIN identity."user" u ON u.id = wi.started_by
		WHERE st.instance_id = $1::uuid AND st.step_def_id = $2 AND st.status = 'in_progress'
		  AND st.service_job_id IS NULL AND wi.status = 'running'`, instanceID, stepDefID).
		Scan(&r.defID, &r.appID, &r.revisionID, &r.startedBy, &r.savedBy, &r.sub, &r.reworks, &r.testRun)
	return r, err
}

func (s *Store) startForecastStepRow(ctx context.Context, row forecastStepRow, def *stepDefRouted) {
	causedBy := row.startedBy
	if row.sub == "system-scheduler" {
		causedBy = ""
	}
	// A run a finished forecast started (its rule fired on
	// forecast_finished) starts no more of them when its forecast ends.
	var fromForecast bool
	_ = s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM workflow.execution e JOIN workflow.automation_rule r ON r.id = e.rule_id
		               WHERE e.instance_id = $1::uuid AND r.trigger_type IN ('forecast_finished', 'optimisation_finished'))`, row.instanceID).Scan(&fromForecast)
	req := ForecastStart{
		ApplicationID: row.appID, RevisionID: row.revisionID, Forecast: def.Forecast,
		CausedBy: causedBy, SavedBy: row.savedBy, Caller: "workflow",
		InstanceID: row.instanceID, StepDefID: row.stepDefID, StepName: def.Name, TestRun: row.testRun,
		FromForecast:   fromForecast,
		IdempotencyKey: fmt.Sprintf("workflow.%s.%s.%d", row.instanceID, row.stepDefID, row.reworks),
	}
	what, doing := "forecast", "Forecasting"
	if def.Type == stepTypeOptimise {
		req.Kind, req.Forecast, req.Optimisation = "optimise", nil, def.Optimisation
		what, doing = "optimisation", "Optimising"
	}
	jobID, err := startForecast(ctx, s.pool, req)
	if err != nil {
		s.finishForecastStep(ctx, row.instanceID, def.ID, "", false, fmt.Sprintf("The %s could not start: %s", what, err.Error()))
		return
	}
	_, _ = s.db.Exec(ctx, `
		UPDATE workflow.workflow_step SET service_job_id = $3::uuid, comment = $4
		WHERE instance_id = $1::uuid AND step_def_id = $2 AND status = 'in_progress' AND service_job_id IS NULL`,
		row.instanceID, row.stepDefID, jobID, doing)
}

// StartWaitingForecastSteps starts the jobs of "Run forecast" and "Run
// optimisation" steps in progress that have none yet: reached inside a
// transaction, or left by a gateway that stopped. It returns how many it
// started.
func (s *Store) StartWaitingForecastSteps(ctx context.Context) int {
	rows, err := s.db.Query(ctx, `
		SELECT st.instance_id::text, st.step_def_id FROM workflow.workflow_step st
		JOIN workflow.workflow_instance wi ON wi.id = st.instance_id
		WHERE st.status = 'in_progress' AND st.service_job_id IS NULL AND wi.status = 'running'
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(wi.steps_snapshot) e
		              WHERE e->>'id' = st.step_def_id AND lower(e->>'type') IN ('forecast', 'step_type_forecast', '6', 'optimise', 'step_type_optimise', '7'))
		LIMIT 100`)
	if err != nil {
		return 0
	}
	type waiting struct{ instance, step string }
	var all []waiting
	for rows.Next() {
		var w waiting
		if rows.Scan(&w.instance, &w.step) == nil {
			all = append(all, w)
		}
	}
	rows.Close()
	n := 0
	for _, w := range all {
		defs, err := s.instanceStepDefs(ctx, w.instance)
		if err != nil {
			continue
		}
		def := findStepDef(defs, w.step)
		if def == nil {
			continue
		}
		row, err := s.forecastStep(ctx, w.instance, w.step)
		if err != nil {
			continue
		}
		s.startForecastStepRow(ctx, row, def)
		s.reconcileInstance(ctx, w.instance, defs)
		s.closeInstanceIfIdle(ctx, w.instance, "completed")
		s.NotifyNewTasks(ctx, w.instance, "")
		n++
	}
	return n
}

// FinishForecastStep moves a workflow on once the forecast job jobID of its
// "Run forecast" step ends: along the step's "done" route when it succeeded,
// its "failed" route otherwise. A failed forecast with no "failed" route
// fails the run. A job that is not the step's current one changes nothing.
func (s *Store) FinishForecastStep(ctx context.Context, instanceID, stepDefID, jobID string, ok bool, comment string) error {
	var current string
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(service_job_id::text, '') FROM workflow.workflow_step
		WHERE instance_id = $1::uuid AND step_def_id = $2 AND status = 'in_progress'`, instanceID, stepDefID).Scan(&current)
	if err != nil || current != jobID {
		return nil // moved on already, cancelled, or another round's job
	}
	s.finishForecastStep(ctx, instanceID, stepDefID, jobID, ok, comment)
	return nil
}

func (s *Store) finishForecastStep(ctx context.Context, instanceID, stepDefID, jobID string, ok bool, comment string) {
	defs, err := s.instanceStepDefs(ctx, instanceID)
	if err != nil {
		return
	}
	def := findStepDef(defs, stepDefID)
	if def == nil {
		return
	}
	decision := "done"
	if !ok {
		decision = "failed"
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE workflow.workflow_step SET status = 'completed', decision = $3, comment = $4, completed_at = now()
		WHERE instance_id = $1::uuid AND step_def_id = $2 AND status = 'in_progress'
		  AND (service_job_id IS NULL OR service_job_id::text = $5)`, instanceID, stepDefID, decision, comment, jobID)
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	if !ok && def.Routes["failed"] == "" {
		// Nowhere to go on failure: the run fails, and says why.
		_, _ = s.db.Exec(ctx, `UPDATE workflow.workflow_step SET status = 'skipped' WHERE instance_id = $1::uuid AND status = 'pending'`, instanceID)
		_, _ = s.db.Exec(ctx, `UPDATE workflow.workflow_instance SET status = 'failed', completed_at = now() WHERE id = $1::uuid AND status = 'running'`, instanceID)
		_, _ = s.db.Exec(ctx, `UPDATE workflow.execution SET status = 'failed', error = $2, completed_at = now()
			WHERE instance_id = $1::uuid AND status = 'running'`, instanceID, comment)
		s.tellStarterForecastFailed(ctx, instanceID, def.Name, comment)
		s.workflowEvent(ctx, instanceID, EventFailed, "", "")
		return
	}
	s.activateNextSteps(ctx, instanceID, stepDefID, decision, defs)
	s.reconcileInstance(ctx, instanceID, defs)
	s.closeInstanceIfIdle(ctx, instanceID, "completed")
	s.NotifyNewTasks(ctx, instanceID, "")
}

// tellStarterForecastFailed tells the person who started a run that its
// forecast failed and the run stopped there.
func (s *Store) tellStarterForecastFailed(ctx context.Context, instanceID, stepName, why string) {
	var startedBy, sub string
	if s.db.QueryRow(ctx, `SELECT wi.started_by::text, COALESCE(u.keycloak_sub, '') FROM workflow.workflow_instance wi
		LEFT JOIN identity."user" u ON u.id = wi.started_by WHERE wi.id = $1::uuid`, instanceID).Scan(&startedBy, &sub) != nil ||
		sub == "system-scheduler" {
		return
	}
	vars := map[string]string{"subject": "The workflow stopped", "message": fmt.Sprintf("%s: %s", stepName, why)}
	_, _ = notification.NewStoreOn(s.db).Notify(ctx, startedBy, "workflow_step_notification", vars, "workflow_instance", instanceID)
}

// instanceStepDefs is the definition an instance runs: its snapshot, or its
// workflow's steps for an instance started before snapshots.
func (s *Store) instanceStepDefs(ctx context.Context, instanceID string) ([]*stepDefRouted, error) {
	var stepsJSON []byte
	if err := s.db.QueryRow(ctx, `
		SELECT COALESCE(wi.steps_snapshot, wd.steps) FROM workflow.workflow_instance wi
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id WHERE wi.id = $1::uuid`, instanceID).Scan(&stepsJSON); err != nil {
		return nil, err
	}
	return parseStepDefsRouted(stepsJSON)
}

func findStepDef(defs []*stepDefRouted, id string) *stepDefRouted {
	for _, d := range defs {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// SetRuleAction sets what a rule does when it fires: "workflow" (its
// workflow, as before), "forecast" (settings, a forecast's) or "optimise"
// (settings, an optimisation's), the settings already checked by the caller
// against the rule's revision.
func (s *Store) SetRuleAction(ctx context.Context, ruleID, action string, settings json.RawMessage) error {
	var forecast, optimisation, advisor json.RawMessage
	empty := len(settings) == 0 || string(settings) == "null"
	switch action {
	case RuleActionAdvisor:
		if empty {
			return fmt.Errorf("%w: an investigation rule needs its investigation's settings", ErrRuleWorkflowInvalid)
		}
		advisor = settings
	case "workflow":
	case RuleActionForecast:
		if empty {
			return fmt.Errorf("%w: a forecast rule needs its forecast's settings", ErrRuleWorkflowInvalid)
		}
		forecast = settings
	case RuleActionOptimise:
		if empty {
			return fmt.Errorf("%w: an optimisation rule needs its optimisation's settings", ErrRuleWorkflowInvalid)
		}
		optimisation = settings
	default:
		return fmt.Errorf("%w: a rule starts a workflow, runs a forecast or an optimisation, or asks the AI Advisor to investigate, not %q", ErrRuleWorkflowInvalid, action)
	}
	_, err := s.db.Exec(ctx, `UPDATE workflow.automation_rule SET action = $2, forecast = $3::jsonb, optimisation = $4::jsonb, advisor = $5::jsonb WHERE id = $1::uuid`,
		ruleID, action, nullRaw(forecast), nullRaw(optimisation), nullRaw(advisor))
	return err
}

// SetRuleSavedBy records the developer who saved a rule last.
func (s *Store) SetRuleSavedBy(ctx context.Context, ruleID, userID string) error {
	_, err := s.db.Exec(ctx, `UPDATE workflow.automation_rule SET saved_by = NULLIF($2, '')::uuid WHERE id = $1::uuid`, ruleID, userID)
	return err
}

func nullRaw(b json.RawMessage) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return []byte(b)
}
