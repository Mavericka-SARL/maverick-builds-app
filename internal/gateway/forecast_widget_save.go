package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// Saving a forecast (MAN-03, AUT-03): the person previews the exact cells a
// result fills in a destination the developer set, and saves them with
// their own rights through the one all-or-nothing write (cell_set.go):
// access rules, workflow locks, closed and posted cells apply as to any
// value they type. A result is saved only while the data it learnt from is
// unchanged; the write's audit event names the run, its cutoff and method,
// and the run keeps a record of every save.

// maxForecastSave bounds one save, as copy values is bounded.
const maxForecastSave = 20_000

// forecastSaveReq names what is saved: a destination of the widget, and
// whose values: "selected" (each series' selected method), "reconciled",
// or a method's id.
type forecastSaveReq struct {
	Destination int    `json:"destination"`
	Method      string `json:"method"`
	// Adjustments are values a person dragged on the chart (where the widget
	// allows it, D22): each one of the save's own cells, by its series' key
	// and period, with the value saved in its place.
	Adjustments []forecastAdjustment `json:"adjustments,omitempty"`
}

// forecastAdjustment is one adjusted value.
type forecastAdjustment struct {
	Key    map[string]string `json:"key"`
	Period string            `json:"period"`
	Value  float64           `json:"value"`
}

// forecastResult is the part of a forecast's result a save reads.
type forecastResult struct {
	Kind string `json:"kind"`
	Time struct {
		DimensionID string `json:"dimension_id"`
		Cutoff      string `json:"cutoff"`
		Periods     []struct {
			Code  string `json:"code"`
			Label string `json:"label"`
		} `json:"periods"`
	} `json:"time"`
	Series []struct {
		Key       map[string]string `json:"key"`
		Selected  string            `json:"selected"`
		Forecasts map[string]struct {
			Mean []*float64 `json:"mean"`
		} `json:"forecasts"`
		Reconciled *struct {
			Mean []*float64 `json:"mean"`
		} `json:"reconciled"`
		// Scores are each method's backtest errors (mape, wape, mae, rmse,
		// bias, …) for this series.
		Scores map[string]map[string]*float64 `json:"scores"`
	} `json:"series"`
	Provenance struct {
		ReadETag      string `json:"read_etag"`
		EngineVersion string `json:"engine_version"`
		DataCutoff    string `json:"data_cutoff"`
	} `json:"provenance"`
	Methods []struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"methods"`
}

// forecastSave is what a preview and a save share.
type forecastSave struct {
	job     *services.Job
	fw      *forecastWidget
	dest    modeledit.ForecastDestination
	method  string
	result  forecastResult
	cells   []cellBatchCell
	skipped int
	hold    heldJob
	// adjusted: values a person dragged; accuracy: accuracy figures added.
	adjusted int
	accuracy int
}

// prepareForecastSave checks a request and builds the cells it would
// write; nil once answered.
func (h *handler) prepareForecastSave(w http.ResponseWriter, r *http.Request) (*actor, *forecastSave) {
	a, fw, job := h.ownForecastRun(w, r)
	if job == nil {
		return nil, nil
	}
	ctx := r.Context()
	var req forecastSaveReq
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return nil, nil
	}
	if fw.Config == nil {
		jsonErr(w, errors.New("this Forecast widget is not set up yet"), http.StatusConflict)
		return nil, nil
	}
	if job.Status != services.StatusSucceeded || len(job.Result) == 0 {
		jsonErr(w, fmt.Errorf("only a finished forecast is saved; this one is %s", job.Status), http.StatusConflict)
		return nil, nil
	}
	if job.RevisionID != fw.RevisionID {
		jsonErr(w, errors.New("this forecast was made in another revision of the model: run it again here"), http.StatusConflict)
		return nil, nil
	}
	if req.Destination < 0 || req.Destination >= len(fw.Config.Destinations) {
		jsonErr(w, errors.New("no such destination"), http.StatusBadRequest)
		return nil, nil
	}
	fs, err := buildForecastSave(job, fw.Config.Destinations[req.Destination], req.Method)
	if err != nil {
		writeStatusErr(w, err)
		return nil, nil
	}
	fs.fw = fw
	if len(req.Adjustments) > 0 {
		if !fw.Config.AllowAdjust {
			jsonErr(w, errors.New("this widget does not let forecasts be adjusted on the chart"), http.StatusBadRequest)
			return nil, nil
		}
		if err := fs.adjust(req.Adjustments); err != nil {
			writeStatusErr(w, err)
			return nil, nil
		}
	}
	if err := h.addAccuracyCells(ctx, fs, fw.Config.Accuracy); err != nil {
		writeStatusErr(w, err)
		return nil, nil
	}
	hold, err := h.personHold(ctx, a, fw)
	if err != nil {
		writeStatusErr(w, err)
		return nil, nil
	}
	fs.hold = hold
	return a, fs
}

// adjust puts each adjustment's value into the cell of the save it names:
// one of the save's own (its series and period), never another.
func (fs *forecastSave) adjust(list []forecastAdjustment) error {
	if len(list) > maxForecastSave {
		return &statusError{status: http.StatusBadRequest, msg: "too many adjustments"}
	}
	keyOf := func(codes map[string]string) string {
		parts := make([]string, 0, len(codes))
		for d, c := range codes {
			parts = append(parts, d+"="+c)
		}
		sort.Strings(parts)
		return strings.Join(parts, "|")
	}
	at := make(map[string]int, len(fs.cells))
	for i, c := range fs.cells {
		at[keyOf(c.DimCodes)] = i
	}
	for _, a := range list {
		if math.IsNaN(a.Value) || math.IsInf(a.Value, 0) {
			return &statusError{status: http.StatusBadRequest, msg: "an adjusted value is not a number"}
		}
		codes := map[string]string{fs.result.Time.DimensionID: a.Period}
		for d, c := range a.Key {
			codes[d] = c
		}
		for d, c := range fs.dest.FixedMembers {
			codes[d] = c
		}
		i, ok := at[keyOf(codes)]
		if !ok {
			return &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("an adjustment names a cell this forecast does not save (%s, %s)", keyOf(a.Key), a.Period)}
		}
		if fs.cells[i].Value != a.Value {
			fs.cells[i].Value = a.Value
			fs.adjusted++
		}
	}
	return nil
}

// addAccuracyCells adds to fs the accuracy figures list saves with a forecast
// of fs's metric: each series' backtest figure of the method saved (each
// series' own choice for "selected" and "reconciled"), at its members and
// the fixed ones, and at the data cutoff when the metric runs along time.
func (h *handler) addAccuracyCells(ctx context.Context, fs *forecastSave, list []modeledit.ForecastAccuracyDest) error {
	for _, a := range list {
		if a.SourceMetricID != fs.dest.SourceMetricID {
			continue
		}
		_, dims, err := h.metricOwnDimensions(ctx, a.MetricID)
		if err != nil {
			return err
		}
		_, alongTime := dims[fs.result.Time.DimensionID]
		for _, s := range fs.result.Series {
			method := fs.method
			if method == "selected" || method == "reconciled" {
				method = s.Selected
			}
			v := s.Scores[method][a.KPI]
			if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
				continue
			}
			codes := map[string]string{}
			for d, c := range s.Key {
				codes[d] = c
			}
			for d, c := range a.FixedMembers {
				codes[d] = c
			}
			if alongTime {
				codes[fs.result.Time.DimensionID] = fs.result.Time.Cutoff
			}
			fs.cells = append(fs.cells, cellBatchCell{MetricID: a.MetricID, DimCodes: codes, Value: *v})
			fs.accuracy++
		}
	}
	if len(fs.cells) > maxForecastSave {
		return &statusError{status: http.StatusRequestEntityTooLarge, msg: fmt.Sprintf("a save writes at most %d values, and this one %d", maxForecastSave, len(fs.cells))}
	}
	return nil
}

// buildForecastSave builds the cells a save of job's result writes into
// dest: method's values ("selected", each series' selected method;
// "reconciled"; or a method's id). Its errors are statusErrors.
func buildForecastSave(job *services.Job, dest modeledit.ForecastDestination, method string) (*forecastSave, error) {
	bad := func(status int, format string, args ...any) error {
		return &statusError{status: status, msg: fmt.Sprintf(format, args...)}
	}
	if job.Status != services.StatusSucceeded || len(job.Result) == 0 {
		return nil, bad(http.StatusConflict, "only a finished forecast is saved; this one is %s", job.Status)
	}
	var in services.ForecastInput
	if err := json.Unmarshal(job.Input, &in); err != nil {
		return nil, err
	}
	if dest.SourceMetricID != in.Target.MetricID {
		return nil, bad(http.StatusBadRequest, "%q takes a forecast of another metric", dest.Label)
	}
	var res forecastResult
	if err := json.Unmarshal(job.Result, &res); err != nil || res.Kind != "forecast" {
		return nil, bad(http.StatusConflict, "this run has no forecast to save")
	}
	if method == "" {
		method = "selected"
	}
	if method != "selected" && method != "reconciled" {
		known := false
		for _, m := range res.Methods {
			known = known || m.ID == method
		}
		if !known {
			return nil, bad(http.StatusBadRequest, "this run has no forecast by %q", method)
		}
	}
	fs := &forecastSave{job: job, dest: dest, method: method, result: res}
	for _, s := range res.Series {
		var mean []*float64
		switch method {
		case "selected":
			if f, ok := s.Forecasts[s.Selected]; ok {
				mean = f.Mean
			}
		case "reconciled":
			if s.Reconciled != nil {
				mean = s.Reconciled.Mean
			}
		default:
			if f, ok := s.Forecasts[method]; ok {
				mean = f.Mean
			}
		}
		if len(mean) != len(res.Time.Periods) {
			fs.skipped++
			continue
		}
		for i, v := range mean {
			if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
				continue
			}
			codes := map[string]string{res.Time.DimensionID: res.Time.Periods[i].Code}
			for d, c := range s.Key {
				codes[d] = c
			}
			for d, c := range dest.FixedMembers {
				codes[d] = c
			}
			fs.cells = append(fs.cells, cellBatchCell{MetricID: dest.MetricID, DimCodes: codes, Value: *v})
		}
	}
	if method == "reconciled" && len(fs.cells) == 0 {
		return nil, bad(http.StatusBadRequest, "this run was not reconciled")
	}
	if len(fs.cells) > maxForecastSave {
		return nil, bad(http.StatusRequestEntityTooLarge, "a save writes at most %d values, and this one %d: narrow the forecast", maxForecastSave, len(fs.cells))
	}
	return fs, nil
}

// forecastDataChanged checks again, before a save, whether the values the
// forecast learnt from changed since the engine read them: that read made
// again as the person, against the tag it had. The tag also moves with what
// is not a value (a workflow's step, a definition, someone's access); then
// the values read again are compared with those the engine read. A change
// is told, never a reason to refuse the save or run it again (owner,
// 2026-12-23).
func (h *handler) forecastDataChanged(fs *forecastSave) (bool, error) {
	return h.jobDataChanged(fs.job, fs.hold, fs.result.Provenance.ReadETag)
}

// jobDataChanged is that check for any job that kept its read: tag is the
// read's tag as its result names it (empty: the one the job kept).
func (h *handler) jobDataChanged(job *services.Job, hold heldJob, tag string) (bool, error) {
	var spec services.SeriesSpec
	if job.ReadDigest == "" || json.Unmarshal(job.ReadSpec, &spec) != nil {
		return false, errors.New("the run did not keep what it read")
	}
	if tag == "" {
		tag = job.ReadTag
	}
	out, unchanged, err := h.services.readSeries(hold, spec, tag)
	if err != nil {
		return false, err
	}
	if unchanged {
		return false, nil
	}
	return out.Digest() != job.ReadDigest, nil
}

// dataChangedWarning is what a person (or a run's note) is told of that
// check: "" when nothing changed.
func dataChangedWarning(fs *forecastSave, changed bool, err error) string {
	return jobDataChangedWarning(fs.job, "forecast", "learnt from", "a new run would learn from the change", changed, err)
}

// jobDataChangedWarning words that check for a job's result: what it is
// ("forecast", "plan"), how it used the data, and what a new run would do.
func jobDataChangedWarning(job *services.Job, what, used, again string, changed bool, err error) string {
	at := "it"
	if job.DataReadAt != nil {
		at = "it at " + job.DataReadAt.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	switch {
	case err != nil:
		return "Whether the data this " + what + " " + used + " changed since the engine read " + at + " could not be checked (" + err.Error() + "); it is saved as it is."
	case changed:
		return "The data this " + what + " " + used + " has changed since the engine read " + at + "; it is saved as it is, and " + again + "."
	}
	return ""
}

// forecastRun is when job ran and on what, kept with each of its saves (in
// the audit event and on the run): its values learnt from the revision's data
// as it was at data_read_at. A value changed later does not make it stale;
// the next forecast learns from it.
func forecastRun(job *services.Job) map[string]string {
	at := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	return map[string]string{"run_queued_at": at(&job.CreatedAt), "run_started_at": at(job.StartedAt),
		"data_read_at": at(job.DataReadAt), "run_finished_at": at(job.FinishedAt),
		"revision_id": job.RevisionID, "revision": job.RevisionName}
}

// forecastWidgetPreview is POST .../runs/{jobId}/preview: the cells a save
// would write, with the values they hold now, and whether the save would
// be refused (a dry run of the same write).
func (h *handler) forecastWidgetPreview(w http.ResponseWriter, r *http.Request) {
	a, fs := h.prepareForecastSave(w, r)
	if fs == nil {
		return
	}
	ctx := r.Context()
	changed, checkErr := h.forecastDataChanged(fs)
	refused := []cellBatchRefusal{}
	if len(fs.cells) > 0 {
		_, err := h.writeCellSet(ctx, a, cellSet{ModelID: fs.fw.ModelID, RevisionID: fs.fw.RevisionID, Cells: fs.cells},
			cellSetOptions{Op: "forecast_preview", DryRun: true, KeepRefusals: 50})
		var r *errCellSetRefused
		switch {
		case errors.As(err, &r):
			refused = r.Refused
		case err != nil:
			h.writeCellSetErr(w, err, "")
			return
		}
	}
	current, labels, dims, err := h.destinationValues(fs)
	if err != nil {
		h.log.Warn().Err(err).Str("job", fs.job.ID).Msg("a forecast preview could not read the destination's values")
	}
	if dims == nil {
		dims = []map[string]string{}
	}
	if labels == nil {
		labels = map[string]map[string]string{}
	}
	const shown = 1000
	rows := make([]map[string]any, 0, min(len(fs.cells), shown))
	var sumNew, sumNow float64
	for i, c := range fs.cells {
		if c.MetricID != fs.dest.MetricID {
			continue // an accuracy figure: counted apart
		}
		now, has := current[destCellKey(dims, fs.dest.MetricID, c.DimCodes)]
		sumNew += c.Value
		if has {
			sumNow += now
		}
		if i < shown {
			row := map[string]any{"members": c.DimCodes, "value": c.Value}
			if has {
				row["current"] = now
			}
			rows = append(rows, row)
		}
	}
	var metricLabel string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, fs.dest.MetricID).Scan(&metricLabel)
	jsonOK(w, map[string]any{
		"destination": map[string]any{"label": fs.dest.Label, "metric_id": fs.dest.MetricID, "metric_label": metricLabel,
			"fixed_members": fs.dest.FixedMembers},
		"method": fs.method, "cells": len(fs.cells) - fs.accuracy, "rows": rows, "shown": len(rows), "skipped_series": fs.skipped,
		"accuracy_values": fs.accuracy, "adjusted_by_hand": fs.adjusted,
		"dimensions": dims, "labels": labels, "total": sumNew, "current_total": sumNow,
		"refused": refused, "can_save": len(fs.cells) > 0 && len(refused) == 0,
		"data_changed": changed, "data_changed_warning": dataChangedWarning(fs, changed, checkErr),
		"data_cutoff": fs.result.Time.Cutoff, "run": forecastRun(fs.job),
	})
}

// forecastWidgetSave is POST .../runs/{jobId}/save.
func (h *handler) forecastWidgetSave(w http.ResponseWriter, r *http.Request) {
	a, fs := h.prepareForecastSave(w, r)
	if fs == nil {
		return
	}
	ctx := r.Context()
	if len(fs.cells) == 0 {
		jsonErr(w, errors.New("this choice has no values to save"), http.StatusBadRequest)
		return
	}
	changed, checkErr := h.forecastDataChanged(fs)
	warning := dataChangedWarning(fs, changed, checkErr)
	res, err := h.writeForecastSave(ctx, a, fs, map[string]string{"widget": fs.fw.ID, "data_changed_since_read": checkedWord(changed, checkErr)},
		map[string]any{"widget_id": fs.fw.ID, "data_changed_since_read": checkedWord(changed, checkErr)})
	if err != nil {
		h.writeCellSetErr(w, err, fmt.Sprintf("some values cannot be written to %s (a lock or an access rule); nothing was saved", fs.dest.Label))
		return
	}
	jsonOK(w, map[string]any{"cells": res.Cells, "recalculating": res.Recalculating, "destination": fs.dest.Label,
		"job_id": fs.job.ID, "data_cutoff": fs.result.Time.Cutoff, "run": forecastRun(fs.job),
		"data_changed": changed, "data_changed_warning": warning})
}

// writeForecastSave writes a save's cells as a, all or nothing, with an
// audit event naming the run, its cutoff, methods, times and revision (and
// audit), and keeps the save on the run (and record).
func (h *handler) writeForecastSave(ctx context.Context, a *actor, fs *forecastSave, audit map[string]string, record map[string]any) (cellSetResult, error) {
	versions := []string{}
	for _, m := range fs.result.Methods {
		if fs.method == "selected" || fs.method == "reconciled" || m.ID == fs.method {
			versions = append(versions, m.ID+" "+m.Version)
		}
	}
	meta := map[string]string{"via": "forecast", "forecast_job": fs.job.ID, "data_cutoff": fs.result.Time.Cutoff,
		"adjusted_by_hand": strconv.Itoa(fs.adjusted), "accuracy_values": strconv.Itoa(fs.accuracy),
		"method": fs.method, "methods": strings.Join(versions, "; "), "engine_version": fs.result.Provenance.EngineVersion,
		"destination": fs.dest.Label}
	run := forecastRun(fs.job)
	for k, v := range run {
		meta[k] = v
	}
	for k, v := range audit {
		meta[k] = v
	}
	res, err := h.writeCellSet(ctx, a, cellSet{ModelID: fs.job.ModelID, RevisionID: fs.job.RevisionID, Cells: fs.cells},
		cellSetOptions{Op: "forecast_save", KeepRefusals: 50, Recalc: recalcBackground, FireGridChange: true, Audit: meta})
	if err != nil {
		return res, err
	}
	app := map[string]any{"at": time.Now().UTC(), "by": a.UserID, "destination": fs.dest.Label,
		"metric_id": fs.dest.MetricID, "fixed_members": fs.dest.FixedMembers, "method": fs.method, "cells": res.Cells,
		"adjusted_by_hand": fs.adjusted, "accuracy_values": fs.accuracy,
		"data_cutoff": fs.result.Time.Cutoff}
	for k, v := range run {
		app[k] = v
	}
	for k, v := range record {
		app[k] = v
	}
	raw, _ := json.Marshal(app)
	if err := services.NewStore(h.db.For(ctx)).AddApplication(ctx, fs.job.ID, raw); err != nil {
		h.log.Error().Err(err).Str("job", fs.job.ID).Msg("a saved forecast's record on its run could not be written")
	}
	return res, nil
}

// destinationValues reads, as the person, the values the destination holds
// now at the cells a save would write, keyed by destCellKey, with the
// members' labels and the destination metric's dimensions in order.
func (h *handler) destinationValues(fs *forecastSave) (map[string]float64, map[string]map[string]string, []map[string]string, error) {
	return h.cellValues(fs.hold, fs.dest.MetricID, fs.cells)
}

// cellValues reads, as the person hold runs for, the values metricID's cells
// hold now (keyed by destCellKey over dims), with the labels of the members
// cells name and the metric's dimensions in order.
func (h *handler) cellValues(hold heldJob, metricID string, cells []cellBatchCell) (map[string]float64, map[string]map[string]string, []map[string]string, error) {
	ctx := hold.ctx
	var gridID string
	if err := h.db.QueryRow(ctx, `SELECT grid_id::text FROM model.grid_metric WHERE metric_id = $1::uuid LIMIT 1`, metricID).Scan(&gridID); err != nil {
		return nil, nil, nil, err
	}
	desc, err := h.gridAsPerson(hold, gridID)
	if err != nil {
		return nil, nil, nil, err
	}
	var order []string
	for _, m := range desc.Metrics {
		if m.ID == metricID {
			order = m.DimensionIDs
		}
	}
	if len(order) == 0 {
		// A metric without its own list is keyed by its grid's dimensions,
		// in the grid's order (services.Shape does the same).
		for _, d := range desc.Dimensions {
			order = append(order, d.ID)
		}
	}
	used := map[string]map[string]bool{}
	for _, c := range cells {
		if c.MetricID != metricID {
			continue
		}
		for d, code := range c.DimCodes {
			if used[d] == nil {
				used[d] = map[string]bool{}
			}
			used[d][code] = true
		}
	}
	labels := map[string]map[string]string{}
	dims := []map[string]string{}
	byID := map[string]services.DescDim{}
	for _, d := range desc.Dimensions {
		byID[d.ID] = d
	}
	for _, id := range order {
		d := byID[id]
		name := d.Label
		if name == "" {
			name = d.Name
		}
		dims = append(dims, map[string]string{"id": id, "name": name})
		labels[id] = map[string]string{}
		for _, m := range d.Members {
			if used[id][m.Code] {
				labels[id][m.Code] = m.Label
			}
		}
	}
	members := map[string][]string{}
	for d, codes := range used {
		if len(codes) > maxReadMembers {
			continue
		}
		for c := range codes {
			members[d] = append(members[d], c)
		}
	}
	q := url.Values{"grid_def_id": {gridID}, "fields": {"cells"}, "metric_ids": {metricID}}
	if b, err := json.Marshal(members); err == nil {
		q.Set("members", string(b))
	}
	resp, err := h.services.readAs(hold, q, "")
	if err != nil {
		return nil, labels, dims, err
	}
	if resp.Status != http.StatusOK {
		return nil, labels, dims, readStatusErr(resp)
	}
	var got services.GridCells
	if err := json.Unmarshal(resp.Body, &got); err != nil {
		return nil, labels, dims, err
	}
	return got.Cells, labels, dims, nil
}

// destCellKey is a cell's key in a grid read: the metric and its members in
// the metric's dimension order.
// forecastWidgetPlan is GET /api/dashboard-widgets/{id}/forecast/runs/
// {jobId}/plan?destination=N: what destination N holds now, as the caller
// sees it, in the cells the run's forecast would fill — for each series and
// forecast period, so the chart shows the plan beside the forecast and
// follows every change to it, a save or a value typed elsewhere.
func (h *handler) forecastWidgetPlan(w http.ResponseWriter, r *http.Request) {
	a, fw, job := h.ownForecastRun(w, r)
	if job == nil {
		return
	}
	ctx := r.Context()
	if fw.Config == nil || job.Status != services.StatusSucceeded || len(job.Result) == 0 {
		jsonOK(w, map[string]any{"values": []any{}})
		return
	}
	n, err := strconv.Atoi(r.URL.Query().Get("destination"))
	if err != nil || n < 0 || n >= len(fw.Config.Destinations) {
		jsonErr(w, errors.New("no such destination"), http.StatusBadRequest)
		return
	}
	dest := fw.Config.Destinations[n]
	fs, err := buildForecastSave(job, dest, "selected")
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	hold, err := h.personHold(ctx, a, fw)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	current, _, dims, err := h.cellValues(hold, dest.MetricID, fs.cells)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	timeDim := fs.result.Time.DimensionID
	values := make([]map[string]any, 0, len(fs.cells))
	for _, c := range fs.cells {
		if c.MetricID != dest.MetricID {
			continue
		}
		key := map[string]string{}
		for d, code := range c.DimCodes {
			if _, fixed := dest.FixedMembers[d]; !fixed && d != timeDim {
				key[d] = code
			}
		}
		row := map[string]any{"key": key, "period": c.DimCodes[timeDim], "value": nil}
		if v, ok := current[destCellKey(dims, dest.MetricID, c.DimCodes)]; ok {
			row["value"] = v
		}
		values = append(values, row)
	}
	var metricLabel string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, dest.MetricID).Scan(&metricLabel)
	jsonOK(w, map[string]any{"destination": map[string]any{"label": dest.Label, "metric_label": metricLabel}, "values": values})
}

func destCellKey(dims []map[string]string, metricID string, codes map[string]string) string {
	parts := []string{metricID}
	for _, d := range dims {
		parts = append(parts, codes[d["id"]])
	}
	return strings.Join(parts, ":")
}

// ── saved settings ───────────────────────────────────────────────────────────

// presetSettings is a person's choices as kept: metrics and dimensions by
// lineage, so they survive a new revision.
type presetSettings struct {
	Metric      string              `json:"metric"`
	Filters     map[string][]string `json:"filters,omitempty"`
	HistoryFrom string              `json:"history_from,omitempty"`
	Horizon     int                 `json:"horizon"`
	Methods     []string            `json:"methods,omitempty"`
	Selection   string              `json:"selection,omitempty"`
	Features    []string            `json:"features,omitempty"`
	Reconcile   bool                `json:"reconcile,omitempty"`
}

// lineages maps ids of table (metric_def or dimension_def) to their
// lineage, or lineages of the revision back to ids (back = true).
func (h *handler) lineages(ctx context.Context, table, revisionID string, keys []string, back bool) (map[string]string, error) {
	if table != "metric_def" && table != "dimension_def" {
		return nil, errors.New("no lineage for " + table)
	}
	col, other := "id", "lineage_id"
	if back {
		col, other = "lineage_id", "id"
	}
	rows, err := h.db.Query(ctx, `SELECT `+col+`::text, `+other+`::text FROM model.`+table+`
		WHERE revision_id = $1::uuid AND `+col+` = ANY($2::uuid[])`, revisionID, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// convertPreset turns a person's choices into what is kept, or back.
func (h *handler) convertPreset(ctx context.Context, revisionID string, in presetSettings, back bool) (presetSettings, error) {
	metrics := append([]string{in.Metric}, in.Features...)
	dims := make([]string, 0, len(in.Filters))
	for d := range in.Filters {
		dims = append(dims, d)
	}
	mm, err := h.lineages(ctx, "metric_def", revisionID, metrics, back)
	if err != nil {
		return in, err
	}
	dm, err := h.lineages(ctx, "dimension_def", revisionID, dims, back)
	if err != nil {
		return in, err
	}
	out := in
	out.Metric = mm[in.Metric]
	out.Features = nil
	for _, f := range in.Features {
		if v, ok := mm[f]; ok {
			out.Features = append(out.Features, v)
		}
	}
	out.Filters = map[string][]string{}
	for d, codes := range in.Filters {
		if v, ok := dm[d]; ok {
			out.Filters[v] = codes
		}
	}
	return out, nil
}

// forecastWidgetPresets is GET and POST /api/dashboard-widgets/{id}/forecast/presets:
// the person's saved settings in this model, and a new one (the same name
// replaces it).
func (h *handler) forecastWidgetPresets(w http.ResponseWriter, r *http.Request) {
	a, fw := h.openForecastWidget(w, r)
	if fw == nil {
		return
	}
	ctx := r.Context()
	db := h.db.For(ctx)
	if r.Method == http.MethodGet {
		kept, err := services.Presets(ctx, db, fw.ModelID, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		out := []map[string]any{}
		for _, p := range kept {
			var ps presetSettings
			if json.Unmarshal(p.Settings, &ps) != nil {
				continue
			}
			cur, err := h.convertPreset(ctx, fw.RevisionID, ps, true)
			if err != nil || cur.Metric == "" {
				continue // its metric is not in this revision
			}
			out = append(out, map[string]any{"id": p.ID, "name": p.Name, "settings": forecastRunReq(cur.asRun()), "updated_at": p.UpdatedAt})
		}
		jsonOK(w, map[string]any{"presets": out})
		return
	}
	var body struct {
		Name     string         `json:"name"`
		Settings forecastRunReq `json:"settings"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" || len(body.Name) > 120 {
		jsonErr(w, errors.New("a saved setting has a name of up to 120 characters"), http.StatusBadRequest)
		return
	}
	if fw.Config == nil || !containsString(fw.Config.MetricIDs, body.Settings.MetricID) {
		jsonErr(w, errors.New("the widget does not offer that metric"), http.StatusBadRequest)
		return
	}
	kept, err := h.convertPreset(ctx, fw.RevisionID, presetFrom(body.Settings), false)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	raw, _ := json.Marshal(kept)
	p, err := services.SavePreset(ctx, db, fw.ModelID, a.UserID, body.Name, raw)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"id": p.ID, "name": p.Name, "settings": body.Settings, "updated_at": p.UpdatedAt})
}

// forecastWidgetPresetDelete is DELETE .../presets/{presetId}.
func (h *handler) forecastWidgetPresetDelete(w http.ResponseWriter, r *http.Request) {
	a, fw := h.openForecastWidget(w, r)
	if fw == nil {
		return
	}
	id := r.PathValue("presetId")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, services.ErrPresetNotFound, http.StatusNotFound)
		return
	}
	err := services.DeletePreset(r.Context(), h.db.For(r.Context()), fw.ModelID, a.UserID, id)
	if errors.Is(err, services.ErrPresetNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"deleted": true})
}

func presetFrom(r forecastRunReq) presetSettings {
	return presetSettings{Metric: r.MetricID, Filters: r.Filters, HistoryFrom: r.HistoryFrom, Horizon: r.Horizon,
		Methods: r.Methods, Selection: r.Selection, Features: r.Features, Reconcile: r.Reconcile}
}

func (p presetSettings) asRun() forecastRunReq {
	return forecastRunReq{MetricID: p.Metric, Filters: p.Filters, HistoryFrom: p.HistoryFrom, Horizon: p.Horizon,
		Methods: p.Methods, Selection: p.Selection, Features: p.Features, Reconcile: p.Reconcile}
}

// checkedWord is that check as a save's record keeps it: yes, no, or
// unknown (it could not be made).
func checkedWord(changed bool, err error) string {
	switch {
	case err != nil:
		return "unknown"
	case changed:
		return "yes"
	}
	return "no"
}
