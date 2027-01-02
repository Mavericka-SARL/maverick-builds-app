package gateway

// Two more triggers for automation rules (docs/ADVISOR_FORECASTING_PLAN.md,
// stage 8, G5; TRG-01), for any action:
//
//   - kpi_threshold: a metric's value for a slice compared with a threshold.
//     It fires when the comparison becomes true, not every time it is
//     checked, and not again within its cooldown. The value is read as the
//     developer who saved the rule; each person an investigation is for is
//     checked against it again (seesChange).
//   - workflow_event: a workflow's run started, a step decided or past its
//     due time, a run ended (internal/workflow/events.go).
//
// trigger_config holds what each needs (migration 227); a loop each database
// runs checks the thresholds and the steps that came past due every minute.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/reporting"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/pkg/wake"
)

const triggerCheckInterval = time.Minute

// kpiConfig is a kpi_threshold trigger's settings.
type kpiConfig struct {
	MetricID string `json:"metric_id"`
	Slice    []struct {
		DimensionID string `json:"dimension_id"`
		Code        string `json:"code"`
	} `json:"slice"`
	Comparison      string  `json:"comparison"`
	Threshold       float64 `json:"threshold"`
	CooldownMinutes int     `json:"cooldown_minutes"`
}

// eventConfig is a workflow_event trigger's settings.
type eventConfig struct {
	WorkflowDefID string   `json:"workflow_def_id"`
	Events        []string `json:"events"`
}

var kpiComparisons = map[string]bool{">": true, ">=": true, "<": true, "<=": true}

// checkTriggerConfig checks a rule's trigger settings against its trigger
// type and revision, and gives them back as they are kept.
func (h *handler) checkTriggerConfig(ctx context.Context, revisionID, triggerType string, raw json.RawMessage) (json.RawMessage, error) {
	empty := len(raw) == 0 || string(raw) == "null" || string(raw) == "{}"
	bad := func(msg string) error { return &statusError{status: http.StatusBadRequest, msg: msg} }
	switch triggerType {
	case "kpi_threshold":
		if empty {
			return nil, bad("a KPI threshold needs its metric, slice, comparison and threshold (trigger_config)")
		}
		var c kpiConfig
		if err := decodeStrictJSON(raw, &c); err != nil {
			return nil, bad("trigger_config is {metric_id, slice: [{dimension_id, code}], comparison, threshold, cooldown_minutes}")
		}
		if !kpiComparisons[c.Comparison] {
			return nil, bad("comparison is one of >, >=, <, <=")
		}
		if c.CooldownMinutes < 0 || c.CooldownMinutes > 7*24*60 {
			return nil, bad("cooldown_minutes is from 0 to 10,080 (a week)")
		}
		if _, err := uuid.Parse(c.MetricID); err != nil {
			return nil, bad("metric_id is a metric's id")
		}
		var ok bool
		_ = h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.metric_def WHERE id = $1::uuid AND revision_id::text = $2)`, c.MetricID, revisionID).Scan(&ok)
		if !ok {
			return nil, bad("the metric is not one of this revision")
		}
		for _, s := range c.Slice {
			var known bool
			_ = h.db.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
				               WHERE d.id::text = $1 AND d.revision_id::text = $2 AND m.code = $3)`, s.DimensionID, revisionID, s.Code).Scan(&known)
			if !known {
				return nil, bad(fmt.Sprintf("%q is not a member of a dimension of this revision", s.Code))
			}
		}
		if grid, err := h.kpiGrid(ctx, c); err != nil || grid == "" {
			return nil, bad("no grid holds the metric with every dimension of the slice")
		}
		if c.Slice == nil {
			c.Slice = c.Slice[:0]
		}
		return json.Marshal(c)
	case "workflow_event":
		var c eventConfig
		if !empty {
			if err := decodeStrictJSON(raw, &c); err != nil {
				return nil, bad("trigger_config is {workflow_def_id, events}")
			}
		}
		for _, e := range c.Events {
			if !slices.Contains(workflow.WorkflowEvents, e) {
				return nil, bad(fmt.Sprintf("%q is not a workflow event; they are %v", e, workflow.WorkflowEvents))
			}
		}
		if c.WorkflowDefID != "" {
			var ok bool
			_ = h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow.workflow_def WHERE id::text = $1 AND (revision_id IS NULL OR revision_id::text = $2))`,
				c.WorkflowDefID, revisionID).Scan(&ok)
			if !ok {
				return nil, bad("the workflow is not one of this revision")
			}
		}
		if c.Events == nil {
			c.Events = []string{}
		}
		return json.Marshal(c)
	default:
		if !empty {
			return nil, bad("trigger_config is for kpi_threshold and workflow_event rules")
		}
		return nil, nil
	}
}

func decodeStrictJSON(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return knownFieldsErr(dec.Decode(v))
}

// kpiGrid is the first grid that holds the metric with every dimension of the
// slice.
func (h *handler) kpiGrid(ctx context.Context, c kpiConfig) (string, error) {
	dims := make([]string, 0, len(c.Slice))
	for _, s := range c.Slice {
		dims = append(dims, s.DimensionID)
	}
	var grid string
	err := h.db.QueryRow(ctx, `
		SELECT gm.grid_id::text FROM model.grid_metric gm
		WHERE gm.metric_id = $1::uuid
		  AND NOT EXISTS (SELECT 1 FROM unnest($2::text[]) d(id)
		                  WHERE NOT EXISTS (SELECT 1 FROM model.grid_dimension gd WHERE gd.grid_id = gm.grid_id AND gd.dimension_id::text = d.id))
		ORDER BY gm.grid_id LIMIT 1`, c.MetricID, dims).Scan(&grid)
	return grid, err
}

// RunTriggerChecks checks, for one database, the KPI thresholds of enabled
// rules and the workflow steps that came past due, every minute.
func (s *Services) RunTriggerChecks(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger, gate wake.Gate) {
	if s == nil {
		return
	}
	wake.Loop(ctx, wake.OrTimer(gate), triggerCheckInterval, func(ctx context.Context) bool {
		if s.h == nil {
			return false
		}
		ctx = s.h.scopeFor(ctx, pool)
		n := s.checkKPIThresholds(ctx, pool, log)
		n += workflow.NewStore(pool).WithLogger(log).FireOverdueSteps(ctx)
		return n > 0
	})
}

// TriggerChecksNextAt is when a database's next step comes past due, for its
// tenant's Waker (a threshold can only be crossed by a change, which wakes
// the tenant anyway).
func TriggerChecksNextAt(ctx context.Context, pool *pgxpool.Pool) (time.Time, error) {
	return workflow.NewStore(pool).NextOverdueAt(ctx)
}

// kpiState is what a threshold saw when last checked.
type kpiState struct {
	Met       bool       `json:"met"`
	Value     *float64   `json:"value,omitempty"`
	CheckedAt time.Time  `json:"checked_at"`
	FiredAt   *time.Time `json:"fired_at,omitempty"`
}

// checkKPIThresholds checks every enabled kpi_threshold rule of the models'
// live revisions and fires those whose comparison became true; it says how
// many fired.
func (s *Services) checkKPIThresholds(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) int {
	h := s.h
	rows, err := h.db.Query(ctx, `
		SELECT r.id::text, r.application_id::text, m.id::text, r.trigger_config, r.trigger_state, COALESCE(r.saved_by::text, '')
		FROM workflow.automation_rule r
		JOIN model.revision rv ON rv.id = r.revision_id
		JOIN core.model m ON m.id = rv.model_id AND m.active_revision_id = r.revision_id
		WHERE r.trigger_type = 'kpi_threshold' AND r.enabled`)
	if err != nil {
		return 0
	}
	type rule struct {
		id, appID, modelID, savedBy string
		config                      kpiConfig
		state                       kpiState
	}
	var list []rule
	for rows.Next() {
		var r rule
		var cfg, st []byte
		if rows.Scan(&r.id, &r.appID, &r.modelID, &cfg, &st, &r.savedBy) != nil {
			continue
		}
		if json.Unmarshal(cfg, &r.config) != nil || r.config.MetricID == "" {
			continue
		}
		_ = json.Unmarshal(st, &r.state)
		list = append(list, r)
	}
	rows.Close()
	store := workflow.NewStore(pool).WithLogger(log)
	fired := 0
	for _, r := range list {
		value, err := s.kpiValue(ctx, r.appID, r.modelID, r.savedBy, r.config)
		if err != nil {
			log.Debug().Err(err).Str("rule", r.id).Msg("a KPI threshold could not be read")
			continue
		}
		met := kpiMet(value, r.config.Comparison, r.config.Threshold)
		now := time.Now()
		cooled := r.state.FiredAt == nil || now.Sub(*r.state.FiredAt) >= time.Duration(r.config.CooldownMinutes)*time.Minute
		fire := met && !r.state.Met && cooled
		next := kpiState{Met: met, Value: &value, CheckedAt: now, FiredAt: r.state.FiredAt}
		if fire {
			next.FiredAt = &now
		}
		raw, _ := json.Marshal(next)
		if _, err := h.db.Exec(ctx, `UPDATE workflow.automation_rule SET trigger_state = $2 WHERE id = $1::uuid`, r.id, raw); err != nil || !fire {
			continue
		}
		members := map[string][]string{}
		for _, sl := range r.config.Slice {
			members[sl.DimensionID] = append(members[sl.DimensionID], sl.Code)
		}
		mraw, _ := json.Marshal(members)
		payload := map[string]string{"metric_id": r.config.MetricID, "value": fmt.Sprint(value), "comparison": r.config.Comparison,
			"threshold": fmt.Sprint(r.config.Threshold), "members": string(mraw)}
		if _, err := store.TriggerRule(context.WithoutCancel(ctx), r.id, r.savedBy, payload); err != nil {
			log.Warn().Err(err).Str("rule", r.id).Msg("a KPI threshold's rule could not fire")
			continue
		}
		fired++
	}
	return fired
}

// kpiValue reads the metric's value for the slice as the person who saved the
// rule.
func (s *Services) kpiValue(ctx context.Context, appID, modelID, userID string, c kpiConfig) (float64, error) {
	h := s.h
	var sub string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(keycloak_sub, '') FROM identity.user WHERE id::text = $1`, userID).Scan(&sub); err != nil || sub == "" {
		return 0, errors.New("the rule's developer is no longer an account here")
	}
	grid, err := h.kpiGrid(ctx, c)
	if err != nil || grid == "" {
		return 0, errors.New("no grid holds the metric with the slice's dimensions")
	}
	sess := reporting.New(s.reader).As(sub)
	pin, err := sess.Pin(ctx, appID, modelID, "")
	if err != nil {
		return 0, err
	}
	filters := map[string]string{}
	for _, sl := range c.Slice {
		filters[sl.DimensionID] = sl.Code
	}
	res, err := sess.QueryGrid(ctx, pin, reporting.GridQuery{GridID: grid, MetricIDs: []string{c.MetricID}, Filters: filters})
	if err != nil {
		return 0, err
	}
	if len(res.Rows) == 0 {
		return 0, errors.New("no value")
	}
	v, ok := res.Rows[0]["value"].(reporting.Value)
	if !ok || v.State != "ok" || v.Value == nil {
		return 0, errors.New("the value is not ready")
	}
	return *v.Value, nil
}

func kpiMet(v float64, comparison string, threshold float64) bool {
	switch comparison {
	case ">":
		return v > threshold
	case ">=":
		return v >= threshold
	case "<":
		return v < threshold
	case "<=":
		return v <= threshold
	}
	return false
}
