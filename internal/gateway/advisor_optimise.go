package gateway

// The AI Advisor's optimisations (docs/ADVISOR_FORECASTING_PLAN.md, stage 7b,
// S7-5): the definitions live in Optimisation widgets (D23); the Advisor runs
// those on dashboards the person may open, within each widget's bounds, as
// the person, through the same job gateway as the widget. Nothing is saved.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/services"
)

func init() {
	advisorTools = append(advisorTools[:len(advisorTools)-2:len(advisorTools)-2], append([]advisorTool{
		{def: providers.ToolDef{Name: "list_optimisations",
			Description: "The optimisations set up in this model's Optimisation widgets that this person may run: what each decides, its objective, its limits (with their index, and whether a run may change their bound) and the dimensions its slice may be narrowed by.",
			Parameters:  schema("")},
			run: func(ctx context.Context, t *advisorTurn, _ json.RawMessage) (any, error) {
				return t.listOptimisations(ctx)
			}},
		{def: providers.ToolDef{Name: "run_optimisation",
			Description: "Runs one of list_optimisations' optimisations as this person: the solver finds the plan that best meets its objective within its limits. Returns whether a plan was found and proven optimal, merely feasible, cut short by the time limit, or impossible (and which limits cannot be met), the objective before and after, the plan's totals per period and how close each limit is. Nothing is saved.",
			Parameters: schema(`"widget_id":{"type":"string","description":"from list_optimisations"},`+
				`"filters":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"narrow the slice: dimension id to member codes, on the dimensions it allows"},`+
				`"limit_values":{"type":"object","additionalProperties":{"type":"number"},"description":"a limit's index (as text) to its bound for this run, for limits whose bound may be changed"}`, "widget_id")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.runOptimisation(ctx, args)
			}},
		{def: providers.ToolDef{Name: "optimisation_result",
			Description: "The result of an optimisation run_optimisation started that was still running.",
			Parameters:  schema(`"job_id":{"type":"string"}`, "job_id")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				var in struct {
					JobID string `json:"job_id"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				return t.awaitOptimisation(ctx, in.JobID, 60*time.Second)
			}},
	}, advisorTools[len(advisorTools)-2:]...)...)
}

// listOptimisations is what list_optimisations answers.
func (t *advisorTurn) listOptimisations(ctx context.Context) (any, error) {
	h := t.s.h
	rows, err := h.db.Query(ctx, `
		SELECT w.id::text, COALESCE(NULLIF(w.title, ''), 'Optimisation'), d.name
		FROM model.dashboard_widget w
		JOIN model.dashboard_def d ON d.id = w.dashboard_id
		JOIN core.model m ON m.id = d.model_id
		WHERE d.model_id = $1::uuid AND w.widget_type = 'optimisation'
		  AND COALESCE(d.revision_id, m.active_revision_id) IS NOT DISTINCT FROM m.active_revision_id
		ORDER BY d.name, w.title`, t.hj.job.ModelID)
	if err != nil {
		return nil, err
	}
	type ref struct{ id, title, dashboard string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.title, &r.dashboard); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	out := []map[string]any{}
	for _, r := range refs {
		ow, err := h.loadOptimisationWidget(ctx, r.id)
		if err != nil || ow.Def == nil || !h.mayOpenDashboard(ctx, t.person, ow.base.DashboardID) {
			continue
		}
		limits := []map[string]any{}
		for i, l := range ow.Def.Limits {
			lim := map[string]any{"index": i, "label": l.Label, "op": l.Op, "bound": l.Bound, "group_by": l.GroupBy}
			if ow.Config != nil && ow.Config.AllowLimitValues && l.Bound != nil && l.Bound.Value != nil {
				lim["bound_may_change"] = true
			}
			limits = append(limits, lim)
		}
		item := map[string]any{"widget_id": r.id, "title": r.title, "dashboard": r.dashboard,
			"decides_metric_id": ow.Def.Decision.MetricID, "integer": ow.Def.Decision.Integer,
			"objective": ow.Def.Objective, "limits": limits, "solver": ow.Def.Solver, "fixed_filters": ow.Def.Filters}
		if ow.Config != nil {
			item["may_narrow_by"] = ow.Config.FilterDimensionIDs
		}
		out = append(out, item)
	}
	return map[string]any{"optimisations": out}, nil
}

// runOptimisation runs a widget's optimisation as the person and waits for it.
func (t *advisorTurn) runOptimisation(ctx context.Context, args json.RawMessage) (any, error) {
	h := t.s.h
	var in struct {
		WidgetID    string             `json:"widget_id"`
		Filters     json.RawMessage    `json:"filters"`
		LimitValues map[string]float64 `json:"limit_values"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, t.hj.job.ModelID, "run_forecasts")
	if err != nil {
		return nil, err
	}
	if mode == policyOff {
		return nil, errors.New("refused: the model's developer does not let the AI Advisor run optimisations for this person; they can use the Optimisation widget")
	}
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" {
		return nil, errors.New("unavailable: " + forecastingDown(st.State))
	}
	ow, err := h.loadOptimisationWidget(ctx, in.WidgetID)
	if err != nil || ow.base.ModelID != t.hj.job.ModelID || !h.mayOpenDashboard(ctx, t.person, ow.base.DashboardID) {
		return nil, errors.New("not_found: no optimisation of this model the person may run has that id")
	}
	if ow.Def == nil {
		return nil, errors.New("not_ready: this Optimisation widget is not set up yet")
	}
	filters, err := filterCodes(in.Filters)
	if err != nil {
		return nil, err
	}
	def, err := optimisationRunInput(ow, optimisationRunReq{Filters: filters, LimitValues: in.LimitValues})
	if err != nil {
		return nil, err
	}
	if mode == policyApproval {
		var title string
		_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(title, ''), 'an optimisation') FROM model.dashboard_widget WHERE id = $1::uuid`, in.WidgetID).Scan(&title)
		return t.proposeRun(ctx, "run_forecasts", "Run the optimisation "+title,
			map[string]any{"kind": "run", "service": "optimise", "widget_id": in.WidgetID, "filters": filters, "limit_values": in.LimitValues})
	}
	job, err := h.startOptimisation(ctx, t.person, ow, def, "")
	var down errServiceUnavailable
	if errors.As(err, &down) {
		return nil, errors.New("unavailable: " + forecastingDown(down.st.State))
	}
	if err != nil {
		return nil, err
	}
	return t.awaitOptimisation(ctx, job.ID, advisorForecastWait)
}

// awaitOptimisation waits for one of the person's optimisations and
// summarises it.
func (t *advisorTurn) awaitOptimisation(ctx context.Context, jobID string, wait time.Duration) (any, error) {
	store := services.NewStore(t.s.h.db.For(ctx))
	deadline := time.Now().Add(wait)
	for {
		job, err := store.Get(ctx, jobID)
		if errors.Is(err, services.ErrNotFound) || (err == nil && (job.ModelID != t.hj.job.ModelID || job.RequestedBy != t.person.UserID || job.Kind != "optimise")) {
			return nil, errors.New("not_found: no such optimisation")
		}
		if err != nil {
			return nil, err
		}
		switch job.Status {
		case services.StatusSucceeded:
			out, err := summariseOptimisation(job)
			// named by its widget's title, so a later turn tells its runs apart
			if m, ok := out.(map[string]any); ok && err == nil && job.SourceWidgetID != "" {
				var title string
				if t.s.h.db.QueryRow(ctx, `SELECT COALESCE(title, '') FROM model.dashboard_widget WHERE id = $1::uuid`, job.SourceWidgetID).Scan(&title) == nil && title != "" {
					m["optimisation"] = title
				}
			}
			return out, err
		case services.StatusFailed, services.StatusCancelled:
			return nil, fmt.Errorf("failed: the optimisation did not finish: %s", firstNonEmpty(job.Error, job.Status))
		}
		if time.Now().After(deadline) {
			return map[string]any{"job_id": job.ID, "status": job.Status,
				"note": "The optimisation is still running; ask for it with optimisation_result and this job_id."}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// summariseOptimisation is what the AI is given of a finished optimisation.
func summariseOptimisation(job *services.Job) (any, error) {
	var r struct {
		Status        string `json:"status"`
		StatusText    string `json:"status_text"`
		ProvenOptimal bool   `json:"proven_optimal"`
		Solver        struct {
			ID  string   `json:"id"`
			Gap *float64 `json:"gap"`
		} `json:"solver"`
		Objective struct {
			Sense  string   `json:"sense"`
			Value  *float64 `json:"value"`
			Before *float64 `json:"before"`
		} `json:"objective"`
		Decisions struct {
			Cells []struct {
				Period string   `json:"period"`
				Before *float64 `json:"before"`
				After  *float64 `json:"after"`
			} `json:"cells"`
		} `json:"decisions"`
		Limits []struct {
			Label  string `json:"label"`
			Op     string `json:"op"`
			Groups []struct {
				Group       any      `json:"group"`
				Bound       float64  `json:"bound"`
				Before      *float64 `json:"before"`
				After       *float64 `json:"after"`
				Binding     bool     `json:"binding"`
				CannotBeMet bool     `json:"cannot_be_met"`
			} `json:"groups"`
		} `json:"limits"`
		Notes []any `json:"notes"`
	}
	if err := json.Unmarshal(job.Result, &r); err != nil {
		return nil, errors.New("the optimisation's result could not be read")
	}
	byPeriod := map[string][2]float64{}
	changed := 0
	for _, c := range r.Decisions.Cells {
		p := byPeriod[c.Period]
		if c.Before != nil {
			p[0] += *c.Before
		}
		if c.After != nil {
			p[1] += *c.After
		}
		byPeriod[c.Period] = p
		if c.After != nil && (c.Before == nil || math.Abs(*c.After-*c.Before) > 1e-9) {
			changed++
		}
	}
	periods := make([]string, 0, len(byPeriod))
	for p := range byPeriod {
		periods = append(periods, p)
	}
	sort.Strings(periods)
	planned := []map[string]any{}
	for _, p := range periods {
		v := byPeriod[p]
		planned = append(planned, map[string]any{"period": p, "before": math.Round(v[0]*100) / 100, "after": math.Round(v[1]*100) / 100})
	}
	limits := []map[string]any{}
	for _, l := range r.Limits {
		binding, impossible, atBound := 0, []any{}, []any{}
		bounds := map[float64]bool{}
		for _, g := range l.Groups {
			bounds[g.Bound] = true
			if g.Binding {
				binding++
				if len(atBound) < 24 {
					atBound = append(atBound, g.Group)
				}
			}
			if g.CannotBeMet {
				impossible = append(impossible, g.Group)
			}
		}
		// which groups are at the bound, and the bound the run used: "which
		// limits bind" names the months, and a what-if's bound is told apart
		lim := map[string]any{"label": l.Label, "op": l.Op, "groups": len(l.Groups), "at_its_bound": binding, "at_bound_for": atBound}
		if len(bounds) == 1 {
			for b := range bounds {
				lim["bound"] = b
			}
		}
		if len(impossible) > 0 {
			lim["cannot_be_met_for"] = impossible
		}
		limits = append(limits, lim)
	}
	out := map[string]any{"job_id": job.ID, "status": r.Status, "status_text": r.StatusText, "proven_optimal": r.ProvenOptimal,
		"solver": r.Solver.ID, "objective": r.Objective, "cells": len(r.Decisions.Cells), "cells_changed": changed,
		"plan_by_period": planned, "limits": limits, "notes": r.Notes, "revision": job.RevisionName}
	if r.Solver.Gap != nil {
		out["gap"] = *r.Solver.Gap
	}
	if r.Objective.Value != nil && r.Objective.Before != nil {
		out["objective_change"] = math.Round((*r.Objective.Value-*r.Objective.Before)*100) / 100
	}
	if job.DataReadAt != nil {
		out["data_as_of"] = job.DataReadAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}
