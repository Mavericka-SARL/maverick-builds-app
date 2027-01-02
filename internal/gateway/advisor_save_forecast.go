package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// saveForecast is the save_forecast tool: a forecast the person ran or read
// in this conversation, saved into an input metric as a values proposal.
// The AI names the run and the destination, never the values: the cells
// are the engine's own forecasts, mapped as the Forecast widget maps them
// (buildForecastSave), and the proposal then goes the way of any other
// (submitValues): checked as the person, decided by the model's policy,
// approved, out of date, undone.
func (t *advisorTurn) saveForecast(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		JobID       string            `json:"job_id"`
		GridID      string            `json:"grid_id"`
		MetricID    string            `json:"metric_id"`
		Members     map[string]string `json:"members"`
		Algorithm   string            `json:"algorithm"`
		Periods     []string          `json:"periods"`
		Decimals    *int              `json:"decimals"`
		Title       string            `json:"title"`
		Reason      string            `json:"reason"`
		Assumptions []string          `json:"assumptions"`
		Effect      string            `json:"effect"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || in.GridID == "" || in.MetricID == "" {
		return nil, errors.New("invalid_request: a save needs a title, a grid and a metric")
	}
	if _, err := uuid.Parse(in.JobID); err != nil {
		return nil, errors.New("invalid_request: job_id is not an id")
	}
	// Only a forecast this conversation ran or read: the person's own, or
	// one reused after its data was read again as them.
	var seen bool
	if err := t.s.h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM service.advisor_evidence
		WHERE (job_id = $1::uuid OR conversation_id = NULLIF($2, '')::uuid)
		  AND tool IN ('run_forecast', 'forecast_result') AND result->>'job_id' = $3)`,
		t.hj.job.ID, t.input.ConversationID, in.JobID).Scan(&seen); err != nil {
		return nil, err
	}
	if !seen {
		return nil, errors.New("not_found: no forecast with that job_id was run or read in this conversation")
	}
	job, err := services.NewStore(t.s.h.db.For(ctx)).Get(ctx, in.JobID)
	if errors.Is(err, services.ErrNotFound) {
		return nil, errors.New("not_found: no such forecast")
	}
	if err != nil {
		return nil, err
	}
	if job.ModelID != t.hj.job.ModelID || job.Service != services.Forecasting || job.Kind != "forecast" {
		return nil, errors.New("not_found: no such forecast")
	}
	var fin services.ForecastInput
	if err := json.Unmarshal(job.Input, &fin); err != nil {
		return nil, err
	}
	grid := t.gridRef(ctx, in.GridID)
	metric := t.metricRefs(ctx, grid, []string{in.MetricID})[0]
	fixed := make(map[string]string, len(in.Members))
	for d, c := range in.Members {
		fixed[t.dimRef(ctx, grid, d)] = c
	}
	fs, err := buildForecastSave(job, modeledit.ForecastDestination{Label: "the destination", SourceMetricID: fin.Target.MetricID,
		MetricID: metric, FixedMembers: fixed}, firstNonEmpty(in.Algorithm, "selected"))
	if err != nil {
		var se *statusError
		if errors.As(err, &se) {
			return nil, fmt.Errorf("refused: %s", se.msg)
		}
		return nil, err
	}
	want := map[string]bool{}
	for _, p := range in.Periods {
		want[p] = true
	}
	scale := 0.0
	if in.Decimals != nil {
		scale = math.Pow(10, float64(min(max(*in.Decimals, 0), 6)))
	}
	cells := make([]proposalCell, 0, len(fs.cells))
	for _, c := range fs.cells {
		if len(want) > 0 && !want[c.DimCodes[fs.result.Time.DimensionID]] {
			continue
		}
		v := c.Value
		if scale > 0 {
			v = math.Round(v*scale) / scale
		}
		cells = append(cells, proposalCell{GridID: grid, MetricID: metric, Members: c.DimCodes, After: significant15(v)})
	}
	if len(cells) == 0 {
		return nil, errors.New("invalid_request: the forecast has no values for those periods")
	}
	if len(cells) > advisorMaxProposalCells {
		return nil, fmt.Errorf("refused: this save is %d cells, and one proposal holds at most %d: save fewer periods at a time", len(cells), advisorMaxProposalCells)
	}
	made := "the best algorithm for each combination"
	if fs.method != "selected" {
		made = "the algorithm " + fs.method
	}
	if fs.method == "reconciled" {
		made = "the reconciled forecasts"
	}
	if scale > 0 {
		made += fmt.Sprintf(", rounded to %d decimals", *in.Decimals)
	}
	read := "when it ran"
	if job.DataReadAt != nil {
		read = job.DataReadAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	assumptions := append(nonNil(in.Assumptions), fmt.Sprintf("The values are forecast run %s's, by %s, learnt from the data as read %s.", job.ID, made, read))
	return t.submitValues(ctx, in.Title, in.Reason, assumptions, in.Effect, job.ID, cells)
}

// saveOptimisation is the save_optimisation tool: the plan an optimisation
// run or read in this conversation found, saved into its decisions' cells as
// a values proposal. As with a forecast, the AI names the run, never the
// values: the cells are the solver's own plan, as the Optimisation widget
// saves it (planCells), and the proposal goes the way of every other.
func (t *advisorTurn) saveOptimisation(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		JobID       string   `json:"job_id"`
		Periods     []string `json:"periods"`
		Title       string   `json:"title"`
		Reason      string   `json:"reason"`
		Assumptions []string `json:"assumptions"`
		Effect      string   `json:"effect"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return nil, errors.New("invalid_request: a save needs a title")
	}
	if _, err := uuid.Parse(in.JobID); err != nil {
		return nil, errors.New("invalid_request: job_id is not an id")
	}
	var seen bool
	if err := t.s.h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM service.advisor_evidence
		WHERE (job_id = $1::uuid OR conversation_id = NULLIF($2, '')::uuid)
		  AND tool IN ('run_optimisation', 'optimisation_result') AND result->>'job_id' = $3)`,
		t.hj.job.ID, t.input.ConversationID, in.JobID).Scan(&seen); err != nil {
		return nil, err
	}
	if !seen {
		return nil, errors.New("not_found: no optimisation with that job_id was run or read in this conversation")
	}
	job, err := services.NewStore(t.s.h.db.For(ctx)).Get(ctx, in.JobID)
	if errors.Is(err, services.ErrNotFound) {
		return nil, errors.New("not_found: no such optimisation")
	}
	if err != nil {
		return nil, err
	}
	if job.ModelID != t.hj.job.ModelID || job.Kind != "optimise" || job.RequestedBy != t.person.UserID {
		return nil, errors.New("not_found: no such optimisation")
	}
	if job.Status != services.StatusSucceeded {
		return nil, fmt.Errorf("refused: the optimisation has not finished (%s)", job.Status)
	}
	var res optimiseResult
	if err := json.Unmarshal(job.Result, &res); err != nil {
		return nil, err
	}
	if res.Status != "optimal" && res.Status != "feasible" {
		return nil, fmt.Errorf("refused: there is no plan to save: %s", firstNonEmpty(res.StatusText, res.Status))
	}
	oin, err := services.ParseOptimiseInput(job.Input)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, p := range in.Periods {
		want[p] = true
	}
	cells := []proposalCell{}
	for _, c := range planCells(res) {
		if len(want) > 0 && !want[c.DimCodes[res.Time.DimensionID]] {
			continue
		}
		cells = append(cells, proposalCell{GridID: oin.GridID, MetricID: c.MetricID, Members: c.DimCodes, After: significant15(c.Value)})
	}
	if len(cells) == 0 {
		return nil, errors.New("invalid_request: the plan changes no cell in those periods")
	}
	if len(cells) > advisorMaxProposalCells {
		return nil, fmt.Errorf("refused: this save is %d cells, and one proposal holds at most %d: save fewer periods at a time", len(cells), advisorMaxProposalCells)
	}
	read := "when it ran"
	if job.DataReadAt != nil {
		read = job.DataReadAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	plan := "a plan proven optimal"
	if res.Status == "feasible" {
		plan = "a feasible plan, not proven optimal"
	}
	assumptions := append(nonNil(in.Assumptions), fmt.Sprintf("The values are optimisation run %s's plan (%s, %s), made from the data as read %s.",
		job.ID, plan, firstNonEmpty(res.Solver.Version, "its solver"), read))
	return t.submitValues(ctx, in.Title, in.Reason, assumptions, in.Effect, job.ID, cells)
}
