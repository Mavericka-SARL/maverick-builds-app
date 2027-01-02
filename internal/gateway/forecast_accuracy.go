package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
)

// Forecasts against actuals (QAL-01, stage 4): once periods a saved forecast
// covered have actual values, each run is measured, by method: how far its
// forecasts were from what happened (WAPE, the absolute errors over the
// actual total), which way they leaned (bias, the errors over the same
// total), and how often the actuals fell inside the intervals. A run is
// measured as the person it ran for, so it compares only what they may see,
// in the model's live revision (metrics and dimensions found again by
// their identity across revisions), and again only when the actuals changed.
// Nothing here is a forecast: the engine's results are only compared.

// maxAccuracyRuns bounds the runs measured in one answer.
const maxAccuracyRuns = 30

// accuracyResult is the part of a forecast's result a measurement reads.
type accuracyResult struct {
	Kind string `json:"kind"`
	Time struct {
		DimensionID string `json:"dimension_id"`
		Cutoff      string `json:"cutoff"`
		Periods     []struct {
			Code string `json:"code"`
		} `json:"periods"`
	} `json:"time"`
	Series []struct {
		Key       map[string]string `json:"key"`
		Selected  string            `json:"selected"`
		Forecasts map[string]struct {
			Mean []*float64            `json:"mean"`
			Lo   map[string][]*float64 `json:"lo"`
			Hi   map[string][]*float64 `json:"hi"`
		} `json:"forecasts"`
		Reconciled *struct {
			Mean []*float64 `json:"mean"`
		} `json:"reconciled"`
	} `json:"series"`
}

// accuracySums add up one method's errors; the figures are made from them,
// so runs can be added together.
type accuracySums struct {
	Values      int            `json:"values"`
	AbsError    float64        `json:"abs_error"`
	Error       float64        `json:"error"`
	AbsActual   float64        `json:"abs_actual"`
	WAPE        any            `json:"wape"`
	Bias        any            `json:"bias"`
	MAE         any            `json:"mae"`
	InsideCount map[string]int `json:"inside,omitempty"`
	Coverage    map[string]any `json:"coverage,omitempty"`
}

func (a *accuracySums) add(forecast, actual float64) {
	a.Values++
	a.AbsError += math.Abs(forecast - actual)
	a.Error += forecast - actual
	a.AbsActual += math.Abs(actual)
}

func (a *accuracySums) merge(b *accuracySums) {
	a.Values += b.Values
	a.AbsError += b.AbsError
	a.Error += b.Error
	a.AbsActual += b.AbsActual
	for k, n := range b.InsideCount {
		if a.InsideCount == nil {
			a.InsideCount = map[string]int{}
		}
		a.InsideCount[k] += n
	}
}

// figures fills the ratios; one with nothing to divide by stays null.
func (a *accuracySums) figures() {
	a.WAPE, a.Bias, a.MAE = nil, nil, nil
	if a.AbsActual > 0 {
		a.WAPE = round4(a.AbsError / a.AbsActual)
		a.Bias = round4(a.Error / a.AbsActual)
	}
	if a.Values > 0 {
		a.MAE = round4(a.AbsError / float64(a.Values))
		a.Coverage = nil
		for k, n := range a.InsideCount {
			if a.Coverage == nil {
				a.Coverage = map[string]any{}
			}
			a.Coverage[k] = round4(float64(n) / float64(a.Values))
		}
	}
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// accuracyMeasurement is what is kept of one run's measurement.
type accuracyMeasurement struct {
	// Periods: the forecast's periods that have actual values now.
	Periods  []string                 `json:"periods"`
	Of       int                      `json:"of"`
	Methods  map[string]*accuracySums `json:"methods"`
	Revision string                   `json:"revision_id"`
	Note     string                   `json:"note,omitempty"`
}

// forecastAccuracy is GET /api/forecasting/accuracy?model_id=: the model's
// saved forecasts against the actuals that came in since, each run and, over
// all of them, each method.
func (h *handler) forecastAccuracy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	store := services.NewStore(h.db.For(ctx))
	jobs, err := store.Saved(ctx, modelID, maxAccuracyRuns)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	kept, err := store.AccuracyOf(ctx, ids)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	totals := map[string]*accuracySums{}
	runs := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		run := map[string]any{"job_id": j.ID, "created_at": j.CreatedAt, "trigger_type": j.TriggerType,
			"requested_by": j.RequestedBy, "applications": j.Applications}
		m, at, err := h.measureForecast(ctx, store, j.ID, kept[j.ID])
		if err != nil {
			run["error"] = err.Error()
		} else {
			run["measured_at"], run["measurement"] = at, m
			for id, sums := range m.Methods {
				if totals[id] == nil {
					totals[id] = &accuracySums{}
				}
				totals[id].merge(sums)
			}
		}
		runs = append(runs, run)
	}
	methods := make([]map[string]any, 0, len(totals))
	for id, t := range totals {
		t.figures()
		methods = append(methods, map[string]any{"method": id, "accuracy": t})
	}
	sort.Slice(methods, func(i, j int) bool { return methods[i]["method"].(string) < methods[j]["method"].(string) })
	jsonOK(w, map[string]any{"runs": runs, "methods": methods})
}

// measureForecast measures one saved run, or answers its kept measurement
// when the actuals it compared did not change since.
func (h *handler) measureForecast(ctx context.Context, store *services.Store, jobID string, kept services.Accuracy) (*accuracyMeasurement, time.Time, error) {
	job, err := store.Get(ctx, jobID)
	if err != nil {
		return nil, time.Time{}, err
	}
	var in services.ForecastInput
	var res accuracyResult
	if json.Unmarshal(job.Input, &in) != nil || json.Unmarshal(job.Result, &res) != nil || res.Kind != "forecast" {
		return nil, time.Time{}, errors.New("this run has no forecast to measure")
	}
	if h.services == nil {
		return nil, time.Time{}, errors.New("forecasting is not installed on this server")
	}
	a, _, err := h.automationPerson(ctx, job.RequestedBy, "")
	if err != nil {
		return nil, time.Time{}, errors.New("the person it ran for is not an active person of this workspace now")
	}
	live, ids, err := h.liveIDs(ctx, job, &in, &res)
	if err != nil {
		return nil, time.Time{}, err
	}
	hold, err := h.personHold(ctx, a, &forecastWidget{ModelID: job.ModelID, RevisionID: live, AppID: job.ApplicationID})
	if err != nil {
		return nil, time.Time{}, err
	}
	filters := map[string][]string{}
	for d, codes := range in.Target.Filters {
		filters[ids[d]] = codes
	}
	spec := services.SeriesSpec{GridID: ids[in.Target.GridID], MetricIDs: []string{ids[in.Target.MetricID]},
		TimeDimensionID: ids[res.Time.DimensionID], Filters: filters}
	etag := ""
	if len(kept.Measurement) > 0 {
		etag = kept.ReadETag
	}
	read, unchanged, err := h.services.readSeries(hold, spec, etag)
	if err != nil {
		return nil, time.Time{}, err
	}
	if unchanged {
		var m accuracyMeasurement
		if json.Unmarshal(kept.Measurement, &m) == nil {
			return &m, kept.MeasuredAt, nil
		}
		if read, _, err = h.services.readSeries(hold, spec, ""); err != nil {
			return nil, time.Time{}, err
		}
	}
	m := compareWithActuals(&res, read, ids, live)
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, time.Time{}, err
	}
	at, err := store.SetAccuracy(ctx, job.ID, job.ModelID, read.ETag, raw)
	if err != nil {
		return nil, time.Time{}, err
	}
	return m, at, nil
}

// liveIDs maps the grid, metric and dimensions a run read to the model's
// live revision (the run's own when it is live or the model has none): a
// grid by its name, metrics and dimensions by their identity across
// revisions. An id with nothing to map to stays as it is.
func (h *handler) liveIDs(ctx context.Context, job *services.Job, in *services.ForecastInput, res *accuracyResult) (string, map[string]string, error) {
	ids := map[string]string{}
	dims := map[string]bool{res.Time.DimensionID: true}
	for d := range in.Target.Filters {
		dims[d] = true
	}
	for _, s := range res.Series {
		for d := range s.Key {
			dims[d] = true
		}
	}
	for d := range dims {
		ids[d] = d
	}
	ids[in.Target.GridID], ids[in.Target.MetricID] = in.Target.GridID, in.Target.MetricID
	var live string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, job.ModelID).Scan(&live); err != nil {
		return "", nil, err
	}
	if live == "" || live == job.RevisionID || job.RevisionID == "" {
		return job.RevisionID, ids, nil
	}
	var grid string
	if err := h.db.QueryRow(ctx, `SELECT ng.id::text FROM model.grid_def og
		JOIN model.grid_def ng ON ng.model_id = og.model_id AND ng.name = og.name AND ng.revision_id = $2::uuid
		WHERE og.id = $1::uuid`, in.Target.GridID, live).Scan(&grid); err != nil {
		return "", nil, errors.New("the live revision has no grid of this name: the run is not measured")
	}
	ids[in.Target.GridID] = grid
	for table, keys := range map[string][]string{"metric_def": {in.Target.MetricID}, "dimension_def": keysOf(dims)} {
		lin, err := h.lineages(ctx, table, job.RevisionID, keys, false)
		if err != nil {
			return "", nil, err
		}
		back, err := h.lineages(ctx, table, live, valuesOf(lin), true)
		if err != nil {
			return "", nil, err
		}
		for id, l := range lin {
			if now, ok := back[l]; ok {
				ids[id] = now
			}
		}
	}
	return live, ids, nil
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func valuesOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// seriesKey names a series by its members, in a stable order.
func seriesKey(key map[string]string) string {
	parts := make([]string, 0, len(key))
	for d, c := range key {
		parts = append(parts, d+"="+c)
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// compareWithActuals measures a result against a read of its target's
// values now (ids maps the result's ids to the read's).
func compareWithActuals(res *accuracyResult, read *services.SeriesRead, ids map[string]string, revision string) *accuracyMeasurement {
	m := &accuracyMeasurement{Periods: []string{}, Of: len(res.Time.Periods), Methods: map[string]*accuracySums{}, Revision: revision}
	at := map[string]int{}
	for i, p := range read.Time.Periods {
		at[p.Code] = i
	}
	actuals := map[string]services.Series{}
	for _, s := range read.Series {
		actuals[seriesKey(s.Key)] = s
	}
	sums := func(id string) *accuracySums {
		if m.Methods[id] == nil {
			m.Methods[id] = &accuracySums{}
		}
		return m.Methods[id]
	}
	value := func(v []*float64, i int) (float64, bool) {
		if i >= len(v) || v[i] == nil || math.IsNaN(*v[i]) || math.IsInf(*v[i], 0) {
			return 0, false
		}
		return *v[i], true
	}
	withActual := map[string]bool{}
	for _, s := range res.Series {
		key := map[string]string{}
		for d, c := range s.Key {
			key[ids[d]] = c
		}
		actual, ok := actuals[seriesKey(key)]
		if !ok {
			continue
		}
		for i, p := range res.Time.Periods {
			j, ok := at[p.Code]
			if !ok || j >= len(actual.Values) || actual.Values[j] == nil {
				continue
			}
			if len(actual.States) > j && actual.States[j] != "" && actual.States[j] != "ok" {
				continue
			}
			a := *actual.Values[j]
			counted := false
			for id, f := range s.Forecasts {
				if v, ok := value(f.Mean, i); ok {
					sums(id).add(v, a)
					counted = true
				}
			}
			if f, ok := s.Forecasts[s.Selected]; ok {
				if v, ok := value(f.Mean, i); ok {
					sel := sums("selected")
					sel.add(v, a)
					for lv, lo := range f.Lo {
						l, okL := value(lo, i)
						u, okU := value(f.Hi[lv], i)
						if okL && okU && a >= l && a <= u {
							if sel.InsideCount == nil {
								sel.InsideCount = map[string]int{}
							}
							sel.InsideCount[lv]++
						}
					}
				}
			}
			if s.Reconciled != nil {
				if v, ok := value(s.Reconciled.Mean, i); ok {
					sums("reconciled").add(v, a)
				}
			}
			if counted {
				withActual[p.Code] = true
			}
		}
	}
	for _, p := range res.Time.Periods {
		if withActual[p.Code] {
			m.Periods = append(m.Periods, p.Code)
		}
	}
	for _, s := range m.Methods {
		s.figures()
	}
	if len(m.Periods) == 0 {
		m.Note = "No actual values yet for the " + strconv.Itoa(m.Of) + " periods it forecast."
	}
	return m
}
