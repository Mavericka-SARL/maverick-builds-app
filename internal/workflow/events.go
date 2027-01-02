package workflow

// Workflow events (docs/ADVISOR_FORECASTING_PLAN.md, stage 8, G5; TRG-01): a
// rule whose trigger is workflow_event fires when a workflow it watches (its
// trigger_config's workflow_def_id; any, when empty) has one of the events it
// names (trigger_config's events; any, when empty): a run started, a step
// approved or rejected, a step past its due time, a run that completed, was
// rejected, failed or was cancelled. Its action is any rule action. A run that
// a workflow-event rule started raises no events itself, so rules cannot set
// one another off in a loop.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The events a workflow_event rule may watch.
const (
	EventSubmitted    = "submitted"
	EventStepApproved = "step_approved"
	EventStepRejected = "step_rejected"
	EventOverdue      = "overdue"
	EventCompleted    = "completed"
	EventRejected     = "rejected"
	EventFailed       = "failed"
	EventCancelled    = "cancelled"
)

// WorkflowEvents are the events a workflow_event rule may name.
var WorkflowEvents = []string{EventSubmitted, EventStepApproved, EventStepRejected, EventOverdue, EventCompleted, EventRejected, EventFailed, EventCancelled}

// eventChainKey marks a context in which a workflow event's rules run: a run
// they start raises no events (its execution row does not name it yet).
type eventChainKey struct{}

// workflowEvent tells the rules watching instanceID's workflow of event.
func (s *Store) workflowEvent(ctx context.Context, instanceID, event, step, userID string) {
	if !validEvent(event) || ctx.Value(eventChainKey{}) != nil {
		return
	}
	var appID, revisionID, defID, defName, startedBy string
	var testRun, chained bool
	err := s.db.QueryRow(ctx, `
		SELECT d.application_id::text, COALESCE(d.revision_id::text, ''), d.id::text, d.name, i.test_run, COALESCE(i.started_by::text, ''),
		       EXISTS (SELECT 1 FROM workflow.execution e JOIN workflow.automation_rule r ON r.id = e.rule_id
		               WHERE e.instance_id = i.id AND r.trigger_type = 'workflow_event')
		FROM workflow.workflow_instance i JOIN workflow.workflow_def d ON d.id = i.workflow_def_id
		WHERE i.id = $1::uuid`, instanceID).Scan(&appID, &revisionID, &defID, &defName, &testRun, &startedBy, &chained)
	if err != nil || testRun || chained {
		return
	}
	if userID == "" {
		userID = startedBy
	}
	payload := map[string]string{"event": event, "workflow": defName, "workflow_def_id": defID, "instance_id": instanceID}
	if step != "" {
		payload["step"] = step
	}
	s.DispatchEventRules(context.WithValue(context.WithoutCancel(ctx), eventChainKey{}, true), appID, revisionID, "workflow_event", defID, userID, payload)
}

func validEvent(event string) bool {
	for _, e := range WorkflowEvents {
		if e == event {
			return true
		}
	}
	return false
}

// FireOverdueSteps tells the rules watching a workflow of each step that is
// past its due time and still waiting, once per step; it says how many.
func (s *Store) FireOverdueSteps(ctx context.Context) int {
	rows, err := s.db.Query(ctx, `
		UPDATE workflow.workflow_step SET overdue_event_at = now()
		WHERE id IN (SELECT id FROM workflow.workflow_step
		             WHERE status = 'in_progress' AND due_at IS NOT NULL AND due_at < now() AND overdue_event_at IS NULL
		             ORDER BY due_at LIMIT 100 FOR UPDATE SKIP LOCKED)
		RETURNING instance_id::text, step_def_id`)
	if err != nil {
		return 0
	}
	type due struct{ instance, step string }
	var list []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.instance, &d.step) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	for _, d := range list {
		s.workflowEvent(ctx, d.instance, EventOverdue, d.step, "")
	}
	return len(list)
}

// NextOverdueAt is when the next waiting step comes due, for its tenant's
// Waker; the zero time when none waits.
func (s *Store) NextOverdueAt(ctx context.Context) (time.Time, error) {
	var next *time.Time
	if err := s.db.QueryRow(ctx, `
		SELECT min(due_at) FROM workflow.workflow_step
		WHERE status = 'in_progress' AND due_at IS NOT NULL AND overdue_event_at IS NULL`).Scan(&next); err != nil || next == nil {
		return time.Time{}, err
	}
	return *next, nil
}

// SetRuleTrigger keeps what a rule's trigger needs beyond its source column,
// and forgets what a KPI threshold last saw.
func (s *Store) SetRuleTrigger(ctx context.Context, ruleID string, config json.RawMessage) error {
	if len(config) == 0 || string(config) == "null" {
		config = json.RawMessage(`{}`)
	}
	if _, err := s.db.Exec(ctx, `UPDATE workflow.automation_rule SET trigger_config = $2, trigger_state = '{}' WHERE id = $1::uuid`,
		ruleID, config); err != nil {
		return fmt.Errorf("rule trigger settings: %w", err)
	}
	return nil
}
