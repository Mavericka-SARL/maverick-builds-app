package gateway

// The AI Advisor's forecasts (docs/ADVISOR_FORECASTING_PLAN.md, stage 7b):
// it asks the Forecasting Engine through the same job gateway as the
// Forecast widget, the API and automation (FCT-01), as the person, and
// interprets what comes back (AUT-02). It never forecasts by itself: with
// forecasting stopped it is told so and has no figure to give.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// advisorForecastWait is how long run_forecast waits for its result before
// handing back the job to ask about again.
const advisorForecastWait = 75 * time.Second

func init() {
	advisorTools = append(advisorTools[:len(advisorTools)-2:len(advisorTools)-2], append([]advisorTool{
		{def: providers.ToolDef{Name: "list_algorithms",
			Description: "The forecasting algorithms this model lets you use now (turned on by its developer and running), with what each needs; and whether forecasting is running on this server.",
			Parameters:  schema("")},
			run: func(ctx context.Context, t *advisorTurn, _ json.RawMessage) (any, error) {
				return t.s.h.advisorAlgorithms(ctx, t.hj.job.ModelID)
			}},
		{def: providers.ToolDef{Name: "run_forecast",
			Description: "Runs a forecast of one input metric over a slice of the grid, learnt from its history as this person may read it: backtests every algorithm on the past, chooses the best per combination, and returns totals per future period, the algorithms' errors (WAPE, MAPE, bias as fractions) and the seasonal baseline's forecast for comparison. Takes from a few seconds to a minute. Nothing is saved.",
			Parameters: schema(`"grid_id":{"type":"string"},"metric_id":{"type":"string","description":"the input metric to forecast"},`+
				`"filters":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"dimension id to member codes: the slice to forecast (a parent covers its subtree); the whole grid when left out"},`+
				`"horizon":{"type":"integer","description":"periods ahead"},"history_from":{"type":"string","description":"first period code to learn from"},`+
				`"history_to":{"type":"string","description":"last period code to learn from (the forecast starts after it)"},`+
				`"algorithms":{"type":"array","items":{"type":"string"},"description":"algorithm ids from list_algorithms; the model's usual ones when left out"},`+
				`"features":{"type":"array","items":{"type":"string"},"description":"other metric ids to learn from, with values planned for the forecast periods"},`+
				`"blank_as_zero":{"type":"array","items":{"type":"string"},"description":"those features whose blank cells mean nothing happened (a promotion flag)"},`+
				`"group_by":{"type":"string","description":"a dimension id: totals per member of it as well"}`,
				"grid_id", "metric_id", "horizon")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.runForecast(ctx, args)
			}},
		{def: providers.ToolDef{Name: "forecast_result",
			Description: "The result of a forecast run_forecast started that was still running.",
			Parameters:  schema(`"job_id":{"type":"string"},"group_by":{"type":"string"}`, "job_id")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				var in struct {
					JobID   string `json:"job_id"`
					GroupBy string `json:"group_by"`
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				return t.awaitForecast(ctx, in.JobID, in.GroupBy, false, 60*time.Second)
			}},
	}, advisorTools[len(advisorTools)-2:]...)...)
}

// advisorAlgorithms is what list_algorithms answers.
func (h *handler) advisorAlgorithms(ctx context.Context, modelID string) (any, error) {
	st := h.services.Status(ctx, services.Forecasting)
	out := map[string]any{"forecasting": st.State, "algorithms": []any{}}
	if st.State != "running" {
		out["note"] = forecastingDown(st.State)
		return out, nil
	}
	algos, err := h.usableAlgorithms(ctx, modelID)
	if err != nil {
		return nil, err
	}
	out["algorithms"] = algos
	return out, nil
}

// usableAlgorithms is the model's forecasting algorithms that run now: turned
// on in the Library and offered by a running engine.
func (h *handler) usableAlgorithms(ctx context.Context, modelID string) ([]map[string]any, error) {
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return nil, err
	}
	cats, err := h.services.presence.Catalogues(ctx, services.Forecasting)
	if err != nil || len(cats) == 0 {
		return []map[string]any{}, err
	}
	lib := h.withRemote(ctx, modelID, services.Merged(cats))
	var cat struct {
		Methods []map[string]any `json:"methods"`
	}
	if err := json.Unmarshal(lib, &cat); err != nil {
		return nil, err
	}
	running := services.NewRunningCatalogueSet(lib)
	out := []map[string]any{}
	for _, m := range cat.Methods {
		id, _ := m["id"].(string)
		if services.CheckMethodSettings([]string{id}, "", settings, running) != nil {
			continue
		}
		a := map[string]any{"id": id, "name": m["name"], "category": m["category"]}
		for _, k := range []string{"description", "covariates", "intervals", "data_leaves", "provider"} {
			if v, ok := m[k]; ok && v != nil && v != "" {
				a[k] = v
			}
		}
		out = append(out, a)
	}
	return out, nil
}

func forecastingDown(state string) string {
	if state == "not_installed" {
		return "Forecasting is not installed on this server: no forecast can be made."
	}
	return "Forecasting is not running on this server now: no forecast can be made until it runs again."
}

// runForecast starts a forecast as the person, or reuses an identical one
// whose data, read again as them, has not changed (S7-4), and waits for it.
func (t *advisorTurn) runForecast(ctx context.Context, args json.RawMessage) (any, error) {
	h := t.s.h
	var in struct {
		GridID      string          `json:"grid_id"`
		MetricID    string          `json:"metric_id"`
		Filters     json.RawMessage `json:"filters"`
		Horizon     int             `json:"horizon"`
		HistoryFrom string          `json:"history_from"`
		HistoryTo   string          `json:"history_to"`
		Algorithms  []string        `json:"algorithms"`
		Features    []string        `json:"features"`
		BlankAsZero []string        `json:"blank_as_zero"`
		GroupBy     string          `json:"group_by"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, t.hj.job.ModelID, "run_forecasts")
	if err != nil {
		return nil, err
	}
	if mode == policyOff {
		return nil, errors.New("refused: the model's developer does not let the AI Advisor run forecasts for this person; they can use the Forecast widget")
	}
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" {
		return nil, errors.New("unavailable: " + forecastingDown(st.State))
	}
	filters, err := filterCodes(in.Filters)
	if err != nil {
		return nil, err
	}
	fi := services.ForecastInput{Target: services.ForecastTarget{GridID: in.GridID, MetricID: in.MetricID, Filters: filters},
		Horizon: in.Horizon, Levels: []int{80}}
	if in.HistoryFrom != "" || in.HistoryTo != "" {
		fi.History = &services.ForecastHistory{From: in.HistoryFrom, To: in.HistoryTo}
	}
	zero := map[string]bool{}
	for _, id := range in.BlankAsZero {
		zero[id] = true
	}
	for _, id := range in.Features {
		f := services.ForecastFeature{MetricID: id}
		if zero[id] {
			f.Blank = "zero"
		}
		fi.Features = append(fi.Features, f)
	}
	fi.Methods = in.Algorithms
	if len(fi.Methods) == 0 {
		usable, err := h.usableAlgorithms(ctx, t.hj.job.ModelID)
		if err != nil {
			return nil, err
		}
		// The model's own algorithms; none that sends data out or runs a
		// tenant's code unless named.
		for _, a := range usable {
			if c, _ := a["category"].(string); c != "remote" && c != "custom" && len(fi.Methods) < services.MaxForecastMethods {
				fi.Methods = append(fi.Methods, a["id"].(string))
			}
		}
	}
	raw, err := json.Marshal(fi)
	if err != nil {
		return nil, err
	}
	checked, err := h.checkForecastInput(ctx, t.hj.job.ModelID, raw)
	if err != nil {
		return nil, err
	}
	if raw, err = json.Marshal(checked); err != nil {
		return nil, err
	}
	if mode == policyApproval {
		var metric string
		_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, in.MetricID).Scan(&metric)
		var slice []string
		for _, codes := range filters {
			slice = append(slice, strings.Join(codes, ", "))
		}
		title := fmt.Sprintf("Run a forecast of %s, %d periods ahead", firstNonEmpty(metric, "a metric"), in.Horizon)
		if len(slice) > 0 {
			title += " (" + strings.Join(slice, " · ") + ")"
		}
		return t.proposeRun(ctx, "run_forecasts", title, map[string]any{"kind": "run", "service": "forecast", "input": json.RawMessage(raw), "group_by": in.GroupBy})
	}
	if job := t.reusableForecast(ctx, raw); job != nil {
		out, err := t.awaitForecast(ctx, job.ID, in.GroupBy, true, advisorForecastWait)
		if m, ok := out.(map[string]any); ok && err == nil {
			m["reused"] = "an identical forecast made " + job.CreatedAt.UTC().Format("2006-01-02 15:04") + " UTC on the same data, read again as this person"
		}
		return out, err
	}
	job, err := h.services.Enqueue(ctx, t.person, services.NewJob{Service: services.Forecasting, Kind: "forecast",
		ApplicationID: t.hj.job.ApplicationID, ModelID: t.hj.job.ModelID, TriggerType: "advisor", Input: raw}, false)
	var down errServiceUnavailable
	if errors.As(err, &down) {
		return nil, errors.New("unavailable: " + forecastingDown(down.st.State))
	}
	if err != nil {
		return nil, err
	}
	return t.awaitForecast(ctx, job.ID, in.GroupBy, false, advisorForecastWait)
}

// filterCodes reads a filter of member codes, one or several per dimension.
func filterCodes(raw json.RawMessage) (map[string][]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var loose map[string]any
	if err := json.Unmarshal(raw, &loose); err != nil {
		return nil, errors.New("filters is an object of dimension id to member codes")
	}
	out := map[string][]string{}
	for dim, v := range loose {
		switch c := v.(type) {
		case string:
			out[dim] = []string{c}
		case []any:
			for _, x := range c {
				if s, ok := x.(string); ok {
					out[dim] = append(out[dim], s)
				}
			}
		default:
			return nil, fmt.Errorf("the filter on %s is not member codes", dim)
		}
	}
	return out, nil
}

// reusableForecast is a finished forecast of the same input in the same
// revision, from the last day, whose data read again as this person is what
// it learnt from: an identical computation, not anyone's reasoning (RUN-01).
func (t *advisorTurn) reusableForecast(ctx context.Context, input json.RawMessage) *services.Job {
	h := t.s.h
	var id string
	err := h.db.QueryRow(ctx, `
		SELECT id::text FROM service.job
		WHERE service = 'forecasting' AND kind = 'forecast' AND model_id = $1::uuid AND status = 'succeeded'
		  AND input = $2::jsonb AND read_digest IS NOT NULL AND created_at > now() - interval '1 day'
		  AND COALESCE(revision_id, (SELECT active_revision_id FROM core.model WHERE id = $1::uuid))
		      = (SELECT active_revision_id FROM core.model WHERE id = $1::uuid)
		ORDER BY created_at DESC LIMIT 1`, t.hj.job.ModelID, input).Scan(&id)
	if err != nil {
		return nil
	}
	job, err := services.NewStore(h.db.For(ctx)).Get(ctx, id)
	if err != nil {
		return nil
	}
	hold := heldJob{ctx: ctx, grant: services.Grant{AppID: t.hj.job.ApplicationID, ModelID: t.hj.job.ModelID, RevisionID: job.RevisionID},
		job: &services.Job{Subject: t.hj.job.Subject}}
	changed, err := h.jobDataChanged(job, hold, "")
	if err != nil || changed {
		return nil
	}
	return job
}

// awaitForecast waits up to wait for a forecast job of this person's (or,
// reused, anyone's whose data was read again as them), then summarises it
// for the AI.
func (t *advisorTurn) awaitForecast(ctx context.Context, jobID, groupBy string, reused bool, wait time.Duration) (any, error) {
	store := services.NewStore(t.s.h.db.For(ctx))
	deadline := time.Now().Add(wait)
	for {
		job, err := store.Get(ctx, jobID)
		if errors.Is(err, services.ErrNotFound) {
			return nil, errors.New("not_found: no such forecast")
		}
		if err != nil {
			return nil, err
		}
		if job.ModelID != t.hj.job.ModelID || job.Service != services.Forecasting || job.Kind != "forecast" {
			return nil, errors.New("not_found: no such forecast")
		}
		// Another person's forecast is reused only through reusableForecast,
		// which read its data again as this person first.
		if job.RequestedBy != t.person.UserID && !reused {
			return nil, errors.New("not_found: no such forecast")
		}
		switch job.Status {
		case services.StatusSucceeded:
			return summariseForecast(job, groupBy)
		case services.StatusFailed, services.StatusCancelled:
			return nil, fmt.Errorf("failed: the forecast did not finish: %s", firstNonEmpty(job.Error, job.Status))
		}
		if time.Now().After(deadline) {
			return map[string]any{"job_id": job.ID, "status": job.Status,
				"note": "The forecast is still running; ask for it with forecast_result and this job_id."}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

type fcForecast struct {
	Mean []*float64            `json:"mean"`
	Lo   map[string][]*float64 `json:"lo"`
	Hi   map[string][]*float64 `json:"hi"`
}

type fcResult struct {
	Status string `json:"status"`
	Metric struct {
		Name  string `json:"name"`
		Label string `json:"label"`
	} `json:"metric"`
	Time struct {
		Name        string `json:"name"`
		Grain       string `json:"grain"`
		HistoryFrom string `json:"history_from"`
		Cutoff      string `json:"cutoff"`
		Periods     []struct {
			Code  string `json:"code"`
			Label string `json:"label"`
		} `json:"periods"`
	} `json:"time"`
	Dimensions []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"dimensions"`
	Series []struct {
		Key       map[string]string     `json:"key"`
		Selected  string                `json:"selected"`
		Forecasts map[string]fcForecast `json:"forecasts"`
		History   []*float64            `json:"history"`
	} `json:"series"`
	Backtest struct {
		Windows     int                       `json:"windows"`
		Overall     map[string]map[string]any `json:"overall"`
		BestOverall string                    `json:"best_overall"`
		Baseline    string                    `json:"baseline"`
		Selected    map[string]int            `json:"selected"`
	} `json:"backtest"`
	Methods []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Failed string `json:"failed"`
	} `json:"methods"`
	Issues      []map[string]any `json:"issues"`
	Assumptions []any            `json:"assumptions"`
}

// summariseForecast is what the AI is given of a finished forecast: per
// future period, the total of the chosen algorithms' forecasts and the
// baseline's; each algorithm's backtest errors; what the checks found.
// Intervals are given for a single combination only: they do not add up.
func summariseForecast(job *services.Job, groupBy string) (any, error) {
	var r fcResult
	if err := json.Unmarshal(job.Result, &r); err != nil {
		return nil, errors.New("the forecast's result could not be read")
	}
	n := len(r.Time.Periods)
	sum := func(pick func(i int) (fcForecast, bool)) []*float64 {
		out := make([]*float64, n)
		for i := range r.Series {
			f, ok := pick(i)
			if !ok {
				continue
			}
			for p := 0; p < n && p < len(f.Mean); p++ {
				if f.Mean[p] == nil {
					continue
				}
				if out[p] == nil {
					out[p] = new(float64)
				}
				*out[p] += *f.Mean[p]
			}
		}
		return out
	}
	chosen := sum(func(i int) (fcForecast, bool) { f, ok := r.Series[i].Forecasts[r.Series[i].Selected]; return f, ok })
	baseline := sum(func(i int) (fcForecast, bool) { f, ok := r.Series[i].Forecasts[r.Backtest.Baseline]; return f, ok })
	periods := []map[string]any{}
	for p := range n {
		row := map[string]any{"period": r.Time.Periods[p].Code, "forecast": round2(chosen[p]), "baseline": round2(baseline[p])}
		if len(r.Series) == 1 {
			if f, ok := r.Series[0].Forecasts[r.Series[0].Selected]; ok && len(f.Lo["80"]) > p {
				row["low_80"], row["high_80"] = round2(f.Lo["80"][p]), round2(f.Hi["80"][p])
			}
		}
		periods = append(periods, row)
	}
	names := map[string]string{}
	for _, m := range r.Methods {
		names[m.ID] = m.Name
	}
	algos := []map[string]any{}
	ids := make([]string, 0, len(r.Backtest.Overall))
	for id := range r.Backtest.Overall {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		sc := r.Backtest.Overall[id]
		a := map[string]any{"id": id, "name": names[id], "chosen_for": r.Backtest.Selected[id]}
		for _, k := range []string{"wape", "mape", "bias_pct", "mae"} {
			if v, ok := sc[k].(float64); ok {
				a[k] = math.Round(v*10000) / 10000
			}
		}
		algos = append(algos, a)
	}
	for _, m := range r.Methods {
		if m.Failed != "" {
			algos = append(algos, map[string]any{"id": m.ID, "name": m.Name, "failed": m.Failed})
		}
	}
	out := map[string]any{
		"job_id": job.ID, "status": r.Status, "metric": firstNonEmpty(r.Metric.Label, r.Metric.Name),
		"learnt_from": r.Time.HistoryFrom + " to " + r.Time.Cutoff, "combinations": len(r.Series),
		"periods": periods, "algorithms": algos, "best_overall": r.Backtest.BestOverall, "baseline": r.Backtest.Baseline,
		"backtest_windows": r.Backtest.Windows, "issues": r.Issues, "assumptions": r.Assumptions,
		"revision": job.RevisionName,
	}
	if job.DataReadAt != nil {
		out["data_as_of"] = job.DataReadAt.UTC().Format(time.RFC3339)
	}
	if groupBy != "" {
		by := map[string][]*float64{}
		for _, s := range r.Series {
			code, ok := s.Key[groupBy]
			if !ok {
				continue
			}
			f, ok := s.Forecasts[s.Selected]
			if !ok {
				continue
			}
			if by[code] == nil {
				by[code] = make([]*float64, n)
			}
			for p := 0; p < n && p < len(f.Mean); p++ {
				if f.Mean[p] == nil {
					continue
				}
				if by[code][p] == nil {
					by[code][p] = new(float64)
				}
				*by[code][p] += *f.Mean[p]
			}
		}
		if len(by) > 0 && len(by) <= 100 {
			rows := map[string][]*float64{}
			for k, v := range by {
				for i := range v {
					v[i] = round2(v[i])
				}
				rows[k] = v
			}
			out["by_member"] = rows
		} else if len(by) > 100 {
			out["by_member_note"] = fmt.Sprintf("%d members: too many to list; filter to fewer", len(by))
		}
	}
	return out, nil
}

func round2(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := math.Round(*v*100) / 100
	return &r
}
