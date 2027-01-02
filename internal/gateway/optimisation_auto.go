package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
)

// Optimisations that run by themselves (owner, 2026-12-30: "make
// optimisation work in triggers and workflows"), as forecasts do
// (forecast_auto.go): a rule whose action is "optimise" — fired by a
// schedule (the Nth working day included), an event or a dashboard button —
// and a workflow's "Run optimisation" step start the same job as the
// Optimisation widget would, from an optimisation definition: the grid it
// plans on, its definition in the widget's shape and whether the plan is
// saved when it ends. It runs as the person whose action started it, or the
// developer who saved the rule or workflow last; its plan is saved as them,
// by the same all-or-nothing write as a value they type, and its end moves
// the workflow on, ends the rule's run and fires optimisation_finished.

// optimisationDef is an optimisation an automation runs.
type optimisationDef struct {
	GridID string `json:"grid_id"`
	// Definition: the optimisation (services.OptimiseInput, its grid the
	// one above), as an Optimisation widget holds it.
	Definition json.RawMessage `json:"definition"`
	// Save: the plan is written into the decisions' cells when the run ends
	// with one; otherwise it is only kept on the run.
	Save bool `json:"save"`
}

// parseOptimisationDef reads a definition strictly.
func parseOptimisationDef(raw json.RawMessage) (*optimisationDef, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("the optimisation's settings are required: its grid and what it decides")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var d optimisationDef
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("the optimisation's settings: %w", err)
	}
	if d.GridID == "" {
		return nil, errors.New("the optimisation's settings name the grid it plans on (grid_id)")
	}
	if len(d.Definition) == 0 || string(d.Definition) == "null" {
		return nil, errors.New("the optimisation's settings hold its definition: what it decides and what it maximises or minimises")
	}
	return &d, nil
}

// checkOptimisationDef checks a definition against the model, for a rule or
// a workflow of appID and revisionID: the grid is the application's and the
// revision's, and the definition fits the grid as an Optimisation widget's
// must (checkOptimisationWidget).
func (h *handler) checkOptimisationDef(ctx context.Context, appID, revisionID string, raw json.RawMessage) (*optimisationDef, *optimisationWidget, error) {
	bad := func(err error) error {
		var se *statusError
		if errors.As(err, &se) {
			return err
		}
		return &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	d, err := parseOptimisationDef(raw)
	if err != nil {
		return nil, nil, bad(err)
	}
	fw := &forecastWidget{GridID: d.GridID}
	err = h.db.QueryRow(ctx, `
		SELECT g.model_id::text, COALESCE(g.revision_id::text, ''), m.application_id::text
		FROM model.grid_def g JOIN core.model m ON m.id = g.model_id WHERE g.id = $1::uuid`, d.GridID).
		Scan(&fw.ModelID, &fw.RevisionID, &fw.AppID)
	if err != nil || fw.AppID != appID {
		return nil, nil, bad(errors.New("the optimisation's grid is not one of this application's"))
	}
	if revisionID != "" && fw.RevisionID != revisionID {
		return nil, nil, bad(errors.New("the optimisation's grid is another revision's"))
	}
	props, err := json.Marshal(map[string]any{"optimisation": map[string]any{"definition": d.Definition}})
	if err != nil {
		return nil, nil, err
	}
	if err := h.checkOptimisationWidget(ctx, d.GridID, props); err != nil {
		return nil, nil, bad(err)
	}
	cfg := &modeledit.OptimisationWidget{Definition: d.Definition}
	in, err := optimisationDefinition(cfg, d.GridID)
	if err != nil {
		return nil, nil, bad(err)
	}
	return d, &optimisationWidget{base: fw, Config: cfg, Def: in}, nil
}

// startAutomatedOptimisation is the optimisation half of the workflow
// package's starter: a rule's or a workflow step's optimisation.
func (h *handler) startAutomatedOptimisation(ctx context.Context, req workflow.ForecastStart) (string, error) {
	d, ow, err := h.checkOptimisationDef(ctx, req.ApplicationID, req.RevisionID, req.Optimisation)
	if err != nil {
		return "", err
	}
	a, why, err := h.automationPerson(ctx, req.CausedBy, req.SavedBy)
	if err != nil {
		return "", errors.New(replaceWord(err.Error(), "forecast", "optimisation"))
	}
	fu := forecastFollowUp{Caller: req.Caller, RuleID: req.RuleID, RuleName: req.RuleName, InstanceID: req.InstanceID,
		StepDefID: req.StepDefID, StepName: req.StepName, TestRun: req.TestRun, FromForecast: req.FromForecast,
		RunAs: a.UserID, RunAsReason: why, GridID: d.GridID, SavePlan: d.Save}
	job, err := h.startOptimisationDef(ctx, a, ow, ow.Def, fu, req.IdempotencyKey)
	if err != nil {
		return "", err
	}
	return job.ID, nil
}

// replaceWord swaps one word in a message written for forecasts.
func replaceWord(s, from, to string) string {
	return string(bytes.ReplaceAll([]byte(s), []byte(from), []byte(to)))
}

// startOptimisationDef stores the job of an automation's optimisation as a,
// with its follow-up: checked as a sees the grid, and waiting for a stopped
// engine (the solver checked against the library seen last), as an
// automation's forecast does.
func (h *handler) startOptimisationDef(ctx context.Context, a *actor, ow *optimisationWidget, in *services.OptimiseInput, fu forecastFollowUp, key string) (*services.Job, error) {
	if h.services == nil || !h.services.Installed(services.Forecasting) {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: serviceNames[services.Forecasting] + " is not installed on this platform. Nothing was started."}
	}
	queue := automatedCallers[fu.Caller]
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" && !queue {
		return nil, errServiceUnavailable{st: st}
	}
	fw := ow.base
	hold, err := h.personHold(ctx, a, fw)
	if err != nil {
		return nil, err
	}
	desc, err := h.gridAsPerson(hold, fw.GridID)
	if err != nil {
		return nil, err
	}
	if err := in.Check(desc); err != nil {
		return nil, &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	if err := h.checkSolver(ctx, fw.ModelID, in); err != nil {
		return nil, err
	}
	raw, err := in.EngineInput()
	if err != nil {
		return nil, err
	}
	follow, err := json.Marshal(fu)
	if err != nil {
		return nil, err
	}
	return h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "optimise", ApplicationID: fw.AppID,
		ModelID: fw.ModelID, RevisionID: fw.RevisionID, TriggerType: fu.Caller, Input: raw, IdempotencyKey: key,
		FollowUp: follow}, queue)
}

// planCells are the cells a plan writes: each decision's value after.
func planCells(res optimiseResult) []cellBatchCell {
	cells := make([]cellBatchCell, 0, len(res.Decisions.Cells))
	for _, c := range res.Decisions.Cells {
		if c.After == nil {
			continue
		}
		codes := map[string]string{res.Time.DimensionID: c.Period}
		for k, v := range c.Key {
			codes[k] = v
		}
		cells = append(cells, cellBatchCell{MetricID: res.Decisions.MetricID, DimCodes: codes, Value: *c.After})
	}
	return cells
}

// optimisationOutcome is what came of an automation's optimisation: its
// plan saved into the decisions' cells, as the person it ran for, when its
// definition says so and it ended with one. A run with no plan (infeasible,
// unbounded, none in time) takes the failed way: there is nothing to go on
// with. The data the run read is checked again first and a change is told,
// never a reason to run it again (D15).
func (h *handler) optimisationOutcome(ctx context.Context, job *services.Job, fu forecastFollowUp) (done bool, note string, saved int) {
	switch job.Status {
	case services.StatusCancelled:
		return false, "The optimisation was cancelled.", 0
	case services.StatusFailed:
		msg := job.Error
		if msg == "" {
			msg = job.ErrorCode
		}
		return false, "The optimisation failed: " + msg, 0
	}
	var res optimiseResult
	if err := json.Unmarshal(job.Result, &res); err != nil {
		return false, "The optimisation's result cannot be read: " + err.Error(), 0
	}
	if res.Status != "optimal" && res.Status != "feasible" {
		return false, "No plan: " + res.StatusText, 0
	}
	status := fmt.Sprintf("a plan (%s)", res.Status)
	if !fu.SavePlan {
		return true, fmt.Sprintf("The optimisation found %s; nothing was to be saved.", status), 0
	}
	if fu.TestRun {
		return true, fmt.Sprintf("Test run: the optimisation found %s; nothing was saved.", status), 0
	}
	if prior := savedByFollowUp(job); prior > 0 {
		return true, fmt.Sprintf("Saved the plan: %d values.", prior), prior
	}
	a, _, err := h.automationPerson(ctx, job.RequestedBy, "")
	if err != nil {
		return false, "Nothing was saved: " + replaceWord(err.Error(), "forecast", "optimisation"), 0
	}
	cells := planCells(res)
	if len(cells) == 0 {
		return false, "Nothing was saved: the plan has no values.", 0
	}
	if len(cells) > maxForecastSave {
		return false, fmt.Sprintf("Nothing was saved: a save writes at most %d values, and this plan %d.", maxForecastSave, len(cells)), 0
	}
	gridID := fu.GridID
	if in, err := services.ParseOptimiseInput(job.Input); err == nil {
		gridID = in.GridID
	}
	fw := &forecastWidget{ModelID: job.ModelID, RevisionID: job.RevisionID, AppID: job.ApplicationID, GridID: gridID}
	hold, err := h.personHold(ctx, a, fw)
	if err != nil {
		return false, "Nothing was saved: " + err.Error(), 0
	}
	changed, checkErr := h.jobDataChanged(job, hold, res.Provenance.ReadETag)
	warning := jobDataChangedWarning(job, "plan", "was made from", "a new run would plan with the change", changed, checkErr)
	run := forecastRun(job)
	meta := map[string]string{"via": "optimisation_automation", "optimisation_job": job.ID, "plan_status": res.Status,
		"solver": res.Solver.Version, "engine_version": res.Provenance.EngineVersion, "caller": fu.Caller,
		"run_as_reason": fu.RunAsReason, "data_changed_since_read": checkedWord(changed, checkErr)}
	if res.Objective.Value != nil {
		meta["objective"] = fmt.Sprint(*res.Objective.Value)
	}
	if fu.RuleName != "" {
		meta["rule"] = fu.RuleName
	}
	if fu.StepName != "" {
		meta["workflow_step"], meta["workflow_instance"] = fu.StepName, fu.InstanceID
	}
	for k, v := range run {
		meta[k] = v
	}
	out, err := h.writeCellSet(ctx, a, cellSet{ModelID: job.ModelID, RevisionID: job.RevisionID, Cells: cells},
		cellSetOptions{Op: "optimisation_save", KeepRefusals: 50, Recalc: recalcBackground, FireGridChange: true, Audit: meta})
	if err != nil {
		var refused *errCellSetRefused
		if errors.As(err, &refused) {
			return false, fmt.Sprintf("Nothing was saved: %d values of the plan cannot be written (a lock or an access rule).", len(refused.Refused)), 0
		}
		return false, "Nothing was saved: " + err.Error(), 0
	}
	app := map[string]any{"at": time.Now().UTC(), "by": a.UserID, "cells": out.Cells, "metric_id": res.Decisions.MetricID,
		"plan_status": res.Status, "automation": true, "caller": fu.Caller, "data_changed_since_read": checkedWord(changed, checkErr)}
	if fu.RuleName != "" {
		app["rule"] = fu.RuleName
	}
	if fu.StepName != "" {
		app["workflow_step"] = fu.StepName
	}
	for k, v := range run {
		app[k] = v
	}
	if raw, err := json.Marshal(app); err == nil {
		if err := services.NewStore(h.db.For(ctx)).AddApplication(ctx, job.ID, raw); err != nil {
			h.log.Error().Err(err).Str("job", job.ID).Msg("a saved plan's record on its run could not be written")
		}
	}
	note = fmt.Sprintf("Saved the plan (%s): %d values.", res.Status, out.Cells)
	if warning != "" {
		note += " " + warning
	}
	return true, note, out.Cells
}
