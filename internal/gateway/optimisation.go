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

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// Optimisation widgets (D23 of docs/ADVISOR_FORECASTING_PLAN.md, PLN-01 and
// PLN-02): a dashboard widget of type optimisation over a grid (ref_id),
// whose definition the developer sets in the widget
// (modeledit.OptimisationWidget). A person who may open the dashboard runs
// it there as themselves, with the Forecasting Engine's HiGHS or CP-SAT,
// narrowing its slice and changing its limits' numbers where the developer
// allows, and saves the plan, when they choose, into the decisions' own
// cells by the same all-or-nothing write as a value they type. Business
// users reach optimisation only here and through the Advisor (D10).

type optimisationWidget struct {
	base *forecastWidget
	// Config and Def are nil while the developer has not set it up.
	Config *modeledit.OptimisationWidget
	Def    *services.OptimiseInput
}

var errOptimisationWidgetNotFound = errors.New("optimisation widget not found")

// loadOptimisationWidget reads a widget of type optimisation.
func (h *handler) loadOptimisationWidget(ctx context.Context, widgetID string) (*optimisationWidget, error) {
	fw, props, err := h.loadServiceWidget(ctx, widgetID, "optimisation", errOptimisationWidgetNotFound)
	if err != nil {
		return nil, err
	}
	ow := &optimisationWidget{base: fw}
	if hasProp(props, "optimisation") {
		cfg, err := modeledit.ParseOptimisationWidget(props)
		if err != nil {
			return nil, fmt.Errorf("the widget's settings: %w", err)
		}
		def, err := optimisationDefinition(cfg, fw.GridID)
		if err != nil {
			return nil, fmt.Errorf("the widget's settings: %w", err)
		}
		ow.Config, ow.Def = cfg, def
	}
	return ow, nil
}

// hasProp is whether props holds key, not null.
func hasProp(props []byte, key string) bool {
	if len(props) == 0 || string(props) == "null" {
		return false
	}
	var root map[string]json.RawMessage
	return json.Unmarshal(props, &root) == nil && len(root[key]) > 0 && string(root[key]) != "null"
}

// optimisationDefinition is cfg's definition over the widget's grid.
func optimisationDefinition(cfg *modeledit.OptimisationWidget, gridID string) (*services.OptimiseInput, error) {
	var def map[string]json.RawMessage
	if err := json.Unmarshal(cfg.Definition, &def); err != nil {
		return nil, fmt.Errorf("widget_props.optimisation.definition is not a JSON object: %w", err)
	}
	if g, ok := def["grid_id"]; ok {
		var named string
		if json.Unmarshal(g, &named) != nil || named != gridID {
			return nil, errors.New("the optimisation runs over the widget's grid (ref_id): leave grid_id out of its definition")
		}
	}
	g, _ := json.Marshal(gridID)
	def["grid_id"] = g
	raw, err := json.Marshal(def)
	if err != nil {
		return nil, err
	}
	return services.ParseOptimiseInput(raw)
}

// openOptimisationWidget loads {id} for a person who may open its
// dashboard; nil once answered.
func (h *handler) openOptimisationWidget(w http.ResponseWriter, r *http.Request) (*actor, *optimisationWidget) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return nil, nil
	}
	ow, err := h.loadOptimisationWidget(ctx, r.PathValue("id"))
	if errors.Is(err, errOptimisationWidgetNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return nil, nil
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, nil
	}
	if !h.mayOpenDashboard(ctx, a, ow.base.DashboardID) {
		jsonErr(w, errOptimisationWidgetNotFound, http.StatusNotFound)
		return nil, nil
	}
	return a, ow
}

// checkServiceWidget checks a Forecast or Optimisation widget's settings
// against its grid when the developer saves the widget.
func (h *handler) checkServiceWidget(ctx context.Context, wType, gridID string, props json.RawMessage) error {
	if wType == "optimisation" {
		return h.checkOptimisationWidget(ctx, gridID, props)
	}
	return h.checkForecastWidget(ctx, gridID, props)
}

// checkOptimisationWidget checks what can be checked without a person:
// the definition's metrics are the grid's and its decisions an input
// metric's of the same revision, its dimensions are the grid's, the
// filters' members exist, and the solver is one the library holds and the
// model has on. Each run checks it again as the person who runs it.
func (h *handler) checkOptimisationWidget(ctx context.Context, gridID string, props json.RawMessage) error {
	if !hasProp(props, "optimisation") {
		return nil
	}
	cfg, err := modeledit.ParseOptimisationWidget(props)
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(gridID); err != nil {
		return errors.New("an Optimisation widget names the grid it plans on (ref_id)")
	}
	def, err := optimisationDefinition(cfg, gridID)
	if err != nil {
		return err
	}
	var modelID, revisionID string
	if err := h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text, '') FROM model.grid_def WHERE id = $1::uuid`, gridID).
		Scan(&modelID, &revisionID); err != nil {
		return errors.New("the Optimisation widget's grid does not exist")
	}
	gridMetrics, err := queryStringSet(ctx, h, `SELECT metric_id::text FROM model.grid_metric WHERE grid_id = $1::uuid`, gridID)
	if err != nil {
		return err
	}
	for _, m := range def.MetricIDs() {
		if !gridMetrics[m] {
			return fmt.Errorf("metric %s is not on the widget's grid", m)
		}
	}
	var isInput bool
	if err := h.db.QueryRow(ctx, `SELECT is_input FROM model.metric_def WHERE id = $1::uuid`, def.Decision.MetricID).Scan(&isInput); err != nil {
		return errors.New("the decisions' metric does not exist")
	}
	if !isInput {
		return errors.New("the decisions are the cells of an input metric, and this one is calculated")
	}
	gridDims := map[string]string{}
	rows, err := h.db.Query(ctx, `SELECT d.id::text, COALESCE(d.dimension_type, '') FROM model.grid_dimension gd
		JOIN model.dimension_def d ON d.id = gd.dimension_id WHERE gd.grid_id = $1::uuid`, gridID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, typ string
		if err := rows.Scan(&id, &typ); err != nil {
			rows.Close()
			return err
		}
		gridDims[id] = typ
	}
	rows.Close()
	if def.TimeDimensionID != "" && gridDims[def.TimeDimensionID] != "time" {
		return errors.New("time_dimension_id is not a time dimension of the grid")
	}
	for d, codes := range def.Filters {
		if _, ok := gridDims[d]; !ok {
			return fmt.Errorf("filter dimension %s is not a dimension of the grid", d)
		}
		members, err := queryStringSet(ctx, h, `SELECT code FROM model.dimension_member WHERE dimension_id = $1::uuid`, d)
		if err != nil {
			return err
		}
		for _, c := range codes {
			if !members[c] {
				return fmt.Errorf("filter member %q is not a member of its dimension", c)
			}
		}
	}
	for _, l := range def.Limits {
		for _, d := range l.GroupBy {
			if _, ok := gridDims[d]; !ok {
				return fmt.Errorf("limit %q groups by a dimension the grid does not have", l.Label)
			}
		}
	}
	for _, d := range cfg.FilterDimensionIDs {
		if typ, ok := gridDims[d]; !ok || typ == "time" {
			return fmt.Errorf("filter dimension %s is not a dimension of the grid, other than time", d)
		}
	}
	return h.checkSolver(ctx, modelID, def)
}

// ── setup and runs ──────────────────────────────────────────────────────────

// optimisationWidgetSetup is GET /api/dashboard-widgets/{id}/optimisation:
// the optimisation as the person may run it — what it decides, its
// objective and limits named, the slice they may narrow (members they can
// see), and whether the engine is running.
func (h *handler) optimisationWidgetSetup(w http.ResponseWriter, r *http.Request) {
	a, ow := h.openOptimisationWidget(w, r)
	if ow == nil {
		return
	}
	ctx := r.Context()
	fw := ow.base
	out := map[string]any{"widget_id": fw.ID, "model_id": fw.ModelID, "revision_id": fw.RevisionID,
		"service_status": h.services.statusOrNone(r, services.Forecasting), "configured": ow.Def != nil}
	if ow.Def == nil || h.services == nil {
		jsonOK(w, out)
		return
	}
	def := ow.Def
	hj, err := h.personHold(ctx, a, fw)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	desc, err := h.gridAsPerson(hj, fw.GridID)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	metricLabel := map[string]string{}
	formatOf := map[string]string{}
	for _, m := range desc.Metrics {
		metricLabel[m.ID] = m.Label
		if m.Label == "" {
			metricLabel[m.ID] = m.Name
		}
		formatOf[m.ID] = m.Format
	}
	dimName := map[string]string{}
	timeDim := def.TimeDimensionID
	for _, d := range desc.Dimensions {
		dimName[d.ID] = d.Label
		if d.Label == "" {
			dimName[d.ID] = d.Name
		}
		if timeDim == "" && d.DimensionType == "time" {
			timeDim = d.ID
		}
	}
	// How each metric the definition reads is written (its format, decimals,
	// currency, percent as fraction), so the widget writes values as grids do.
	formats := h.metricFormats(ctx, fw.ModelID, def.MetricIDs())
	value := func(v *services.OptimiseValue) any {
		switch {
		case v == nil:
			return nil
		case v.Value != nil:
			return map[string]any{"value": *v.Value}
		default:
			return map[string]any{"metric_id": v.MetricID, "metric_label": metricLabel[v.MetricID], "value_format": formats[v.MetricID]}
		}
	}
	limits := []map[string]any{}
	for i, l := range def.Limits {
		groups := []string{}
		for _, d := range l.GroupBy {
			groups = append(groups, dimName[d])
		}
		limits = append(limits, map[string]any{"index": i, "label": l.Label, "op": l.Op, "bound": value(l.Bound),
			"coefficient": value(l.Coefficient), "group_by": groups,
			"adjustable": ow.Config.AllowLimitValues && l.Bound != nil && l.Bound.Value != nil})
	}
	fixed := []map[string]any{}
	narrow := map[string]bool{}
	for _, d := range ow.Config.FilterDimensionIDs {
		narrow[d] = true
	}
	for d, codes := range def.Filters {
		if !narrow[d] {
			fixed = append(fixed, map[string]any{"dimension_id": d, "name": dimName[d], "members": codes})
		}
	}
	sort.Slice(fixed, func(i, j int) bool { return fixed[i]["name"].(string) < fixed[j]["name"].(string) })
	out["decision"] = map[string]any{"metric_id": def.Decision.MetricID, "label": metricLabel[def.Decision.MetricID],
		"format": formatOf[def.Decision.MetricID], "value_format": formats[def.Decision.MetricID], "integer": def.Decision.Integer,
		"lower": value(def.Decision.Lower), "upper": value(def.Decision.Upper)}
	out["objective"] = map[string]any{"sense": def.Objective.Sense, "coefficient": value(def.Objective.Coefficient)}
	out["limits"] = limits
	out["solver"] = def.Solver
	// The solver as the library names it.
	out["solver_name"] = def.Solver
	if set := h.knownLibrary(ctx); set != nil {
		if sv, ok := set.Solver(def.Solver); ok {
			out["solver_name"] = sv.Name
		}
	}
	out["time_limit_seconds"] = def.TimeLimit
	out["time"] = map[string]any{"dimension_id": timeDim, "name": dimName[timeDim]}
	out["filters"] = filterChoices(desc, ow.Config.FilterDimensionIDs, def.Filters)
	out["fixed_filters"] = fixed
	// The grid's dimensions and their members' labels, for the widget's
	// charts (a plan broken down by product, say); time and dimensions with
	// very many members are named without their labels.
	dimsOut := []map[string]any{}
	labels := map[string]map[string]string{}
	for _, d := range desc.Dimensions {
		dimsOut = append(dimsOut, map[string]any{"id": d.ID, "name": dimName[d.ID], "time": d.DimensionType == "time"})
		if d.DimensionType == "time" || len(d.Members) > 2000 {
			continue
		}
		labels[d.ID] = map[string]string{}
		for _, m := range d.Members {
			labels[d.ID][m.Code] = m.Label
		}
	}
	out["dimensions"] = dimsOut
	out["labels"] = labels
	jsonOK(w, out)
}

// filterChoices are the dimensions of ids a person may narrow by, with the
// members they can see and the defaults among them.
func filterChoices(desc services.GridDesc, ids []string, defaults map[string][]string) []map[string]any {
	dims := map[string]services.DescDim{}
	for _, d := range desc.Dimensions {
		dims[d.ID] = d
	}
	out := []map[string]any{}
	for _, id := range ids {
		d, ok := dims[id]
		if !ok {
			continue // hidden from the person, or gone
		}
		members := []map[string]any{}
		visible := map[string]bool{}
		for _, m := range d.Members {
			if m.Formula != "" {
				continue
			}
			visible[m.Code] = true
			members = append(members, map[string]any{"code": m.Code, "label": m.Label, "parent": m.ParentCode})
		}
		def := []string{}
		for _, c := range defaults[id] {
			if visible[c] {
				def = append(def, c)
			}
		}
		name := d.Label
		if name == "" {
			name = d.Name
		}
		out = append(out, map[string]any{"dimension_id": d.ID, "name": name, "members": members, "default": def})
	}
	return out
}

// optimisationRunReq is a person's run: the slice narrowed by the widget's
// filter dimensions, and limits' numbers changed where the widget allows.
type optimisationRunReq struct {
	Filters map[string][]string `json:"filters,omitempty"`
	// LimitValues: a limit's index (as text) → its bound for this run.
	LimitValues map[string]float64 `json:"limit_values,omitempty"`
}

// optimisationWidgetRuns is GET (the person's own runs of this widget) and
// POST (a run) /api/dashboard-widgets/{id}/
// optimisation/runs.
func (h *handler) optimisationWidgetRuns(w http.ResponseWriter, r *http.Request) {
	a, ow := h.openOptimisationWidget(w, r)
	if ow == nil {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		// This widget's runs only: each Optimisation widget is its own
		// optimisation.
		jobs, err := services.NewStore(h.db.For(ctx)).ListStartedBy(ctx, services.Forecasting, "optimise", ow.base.ModelID, a.UserID, ow.base.ID, 20)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if jobs == nil {
			jobs = []*services.Job{}
		}
		jsonOK(w, map[string]any{"runs": jobs})
		return
	}
	if ow.Def == nil {
		jsonErr(w, errors.New("this Optimisation widget is not set up yet"), http.StatusConflict)
		return
	}
	var req optimisationRunReq
	if err := decodeStrict(r, &req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKeyRe.MatchString(key) {
		jsonErr(w, errors.New("Idempotency-Key is 1 to 200 letters, digits and . _ : -"), http.StatusBadRequest)
		return
	}
	in, err := optimisationRunInput(ow, req)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	job, err := h.startOptimisation(ctx, a, ow, in, key)
	h.answerEnqueued(w, r, job, err)
}

// optimisationRunInput is the widget's definition with req applied.
func optimisationRunInput(ow *optimisationWidget, req optimisationRunReq) (*services.OptimiseInput, error) {
	in := *ow.Def
	in.Filters = map[string][]string{}
	for d, codes := range ow.Def.Filters {
		in.Filters[d] = codes
	}
	allowed := map[string]bool{}
	for _, d := range ow.Config.FilterDimensionIDs {
		allowed[d] = true
	}
	for d, codes := range req.Filters {
		if !allowed[d] {
			return nil, fmt.Errorf("this widget does not let its slice be narrowed by dimension %s", d)
		}
		if len(codes) == 0 {
			delete(in.Filters, d)
			continue
		}
		if len(codes) > 500 {
			return nil, errors.New("a filter names at most 500 members")
		}
		in.Filters[d] = codes
	}
	if len(in.Filters) == 0 {
		in.Filters = nil
	}
	if len(req.LimitValues) > 0 {
		if !ow.Config.AllowLimitValues {
			return nil, errors.New("this widget's limits are fixed")
		}
		in.Limits = append([]services.OptimiseLimit(nil), ow.Def.Limits...)
		for k, v := range req.LimitValues {
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(in.Limits) {
				return nil, fmt.Errorf("limit_values: %q is not a limit of the widget", k)
			}
			if in.Limits[i].Bound == nil || in.Limits[i].Bound.Value == nil {
				return nil, fmt.Errorf("limit %q is bounded by a metric, not a number", in.Limits[i].Label)
			}
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("limit %q: its bound is a number", in.Limits[i].Label)
			}
			val := v
			in.Limits[i].Bound = &services.OptimiseValue{Value: &val}
		}
	}
	return &in, nil
}

// startOptimisation runs in as a, checked again against the grid as a sees
// it and the model's solver settings. The engine must be running: an
// optimisation someone waits for is not queued for a stopped one.
func (h *handler) startOptimisation(ctx context.Context, a *actor, ow *optimisationWidget, in *services.OptimiseInput, key string) (*services.Job, error) {
	if h.services == nil || !h.services.Installed(services.Forecasting) {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: serviceNames[services.Forecasting] + " is not installed on this platform. Nothing was started."}
	}
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" {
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
	return h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "optimise", ApplicationID: fw.AppID,
		ModelID: fw.ModelID, RevisionID: fw.RevisionID, TriggerType: "widget", Input: raw, IdempotencyKey: key,
		SourceWidgetID: fw.ID}, false)
}

// ownOptimisationRun loads the person's own run of this widget; nil once
// answered. Another widget's run is not this one's to show or save: its
// plan is another optimisation's.
func (h *handler) ownOptimisationRun(w http.ResponseWriter, r *http.Request) (*actor, *optimisationWidget, *services.Job) {
	a, ow := h.openOptimisationWidget(w, r)
	if ow == nil {
		return nil, nil, nil
	}
	job := h.ownWidgetJob(w, r, a, ow.base, "optimise")
	if job == nil {
		return nil, nil, nil
	}
	if job.SourceWidgetID != ow.base.ID {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil, nil, nil
	}
	return a, ow, job
}

// optimisationWidgetRun is GET .../optimisation/runs/{jobId}.
func (h *handler) optimisationWidgetRun(w http.ResponseWriter, r *http.Request) {
	_, _, job := h.ownOptimisationRun(w, r)
	if job == nil {
		return
	}
	jsonOK(w, forecastJobAnswer{Job: job, Service: h.services.statusOrNone(r, services.Forecasting)})
}

// optimisationWidgetRunCancel is POST .../optimisation/runs/{jobId}/cancel.
func (h *handler) optimisationWidgetRunCancel(w http.ResponseWriter, r *http.Request) {
	_, _, job := h.ownOptimisationRun(w, r)
	if job == nil {
		return
	}
	if services.Final(job.Status) {
		jsonErr(w, fmt.Errorf("the optimisation has finished already (%s)", job.Status), http.StatusConflict)
		return
	}
	job, err := services.NewStore(h.db.For(r.Context())).Cancel(r.Context(), job.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, job)
}

// knownLibrary is the Forecasting Engine's library: its running engines,
// else the last any of them reported; nil when none ever has.
func (h *handler) knownLibrary(ctx context.Context) *services.RunningCatalogueSet {
	if h.services == nil {
		return nil
	}
	if cats, err := h.services.presence.Catalogues(ctx, services.Forecasting); err == nil && len(cats) > 0 {
		return services.NewRunningCatalogueSet(services.Merged(cats))
	}
	if last, err := h.services.presence.LastCatalogues(ctx, services.Forecasting); err == nil && len(last) > 0 {
		return services.NewRunningCatalogueSet(services.Merged(last))
	}
	return nil
}

// errLibraryUnknown answers a check that needs the engine's library before
// any engine has reported it: nothing here knows its solvers or figures.
var errLibraryUnknown = &statusError{status: http.StatusServiceUnavailable,
	msg: "forecasting has not reported what it offers yet: start it once, then save again"}

// checkSolver refuses a solver the engine's library does not hold, a
// definition the solver cannot take (the library says what it needs), or a
// solver the model turned off or pinned to another version.
func (h *handler) checkSolver(ctx context.Context, modelID string, in *services.OptimiseInput) error {
	set := h.knownLibrary(ctx)
	if set == nil {
		return errLibraryUnknown
	}
	sv, ok := set.Solver(in.Solver)
	if !ok {
		return &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("solver %q is not offered on this server", in.Solver)}
	}
	if sv.NeedsUpperBound && in.Decision.Upper == nil {
		return &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("%s needs an upper bound for the decisions", sv.Name)}
	}
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return err
	}
	if err := services.CheckMethodSettings([]string{in.Solver}, "", settings, set); err != nil {
		return &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	return nil
}

// ── a run's result, previewed and saved ─────────────────────────────────────

type optimiseResult struct {
	Status     string `json:"status"`
	StatusText string `json:"status_text"`
	Decisions  struct {
		MetricID string `json:"metric_id"`
		Cells    []struct {
			Key    map[string]string `json:"key"`
			Period string            `json:"period"`
			Before *float64          `json:"before"`
			After  *float64          `json:"after"`
		} `json:"cells"`
	} `json:"decisions"`
	Objective struct {
		Value *float64 `json:"value"`
	} `json:"objective"`
	Solver struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"solver"`
	Time struct {
		DimensionID string `json:"dimension_id"`
	} `json:"time"`
	Provenance struct {
		ReadETag      string `json:"read_etag"`
		EngineVersion string `json:"engine_version"`
	} `json:"provenance"`
}

// optimisationWidgetSave is POST .../optimisation/runs/{jobId}/preview (a
// dry run of the save: the cells, before and after, and what would be
// refused) and .../save (the plan's decisions written into their own cells
// as the caller, all or nothing, audited with the run). The data the run
// read is checked again first: a change is told, never a refusal (D15).
func (h *handler) optimisationWidgetSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, ow, job := h.ownOptimisationRun(w, r)
	if job == nil {
		return
	}
	preview := strings.HasSuffix(r.URL.Path, "/preview")
	if job.Status != services.StatusSucceeded {
		jsonErr(w, fmt.Errorf("the run has not finished (%s)", job.Status), http.StatusConflict)
		return
	}
	var res optimiseResult
	if err := json.Unmarshal(job.Result, &res); err != nil {
		jsonErr(w, fmt.Errorf("the run's result cannot be read: %w", err), http.StatusInternalServerError)
		return
	}
	if res.Status != "optimal" && res.Status != "feasible" {
		jsonErr(w, fmt.Errorf("there is no plan to save: %s", res.StatusText), http.StatusConflict)
		return
	}
	cells := planCells(res)
	if len(cells) > maxForecastSave {
		jsonErr(w, fmt.Errorf("a save writes at most %d values, and this one %d", maxForecastSave, len(cells)), http.StatusRequestEntityTooLarge)
		return
	}
	// The grid the run read: the widget's when it ran.
	gridID := ow.base.GridID
	if in, err := services.ParseOptimiseInput(job.Input); err == nil {
		gridID = in.GridID
	}
	fw := *ow.base
	fw.RevisionID, fw.GridID = job.RevisionID, gridID
	hold, err := h.personHold(ctx, a, &fw)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	changed, checkErr := h.jobDataChanged(job, hold, res.Provenance.ReadETag)
	warning := jobDataChangedWarning(job, "plan", "was made from", "a new run would plan with the change", changed, checkErr)
	set := cellSet{ModelID: job.ModelID, RevisionID: job.RevisionID, Cells: cells}
	if preview {
		refused := []cellBatchRefusal{}
		_, err := h.writeCellSet(ctx, a, set, cellSetOptions{Op: "optimisation_preview", DryRun: true, KeepRefusals: 50})
		var rf *errCellSetRefused
		switch {
		case errors.As(err, &rf):
			refused = rf.Refused
		case err != nil:
			h.writeCellSetErr(w, err, "")
			return
		}
		jsonOK(w, map[string]any{"cells": len(cells), "refused": refused, "can_save": len(cells) > 0 && len(refused) == 0,
			"status": res.Status, "status_text": res.StatusText, "objective": res.Objective.Value,
			"data_changed": changed, "data_changed_warning": warning, "run": forecastRun(job)})
		return
	}
	run := forecastRun(job)
	meta := map[string]string{"via": "optimisation_widget", "widget": ow.base.ID, "optimisation_job": job.ID, "plan_status": res.Status,
		"solver": res.Solver.Version, "engine_version": res.Provenance.EngineVersion, "data_changed_since_read": checkedWord(changed, checkErr)}
	if res.Objective.Value != nil {
		meta["objective"] = fmt.Sprint(*res.Objective.Value)
	}
	for k, v := range run {
		meta[k] = v
	}
	out, err := h.writeCellSet(ctx, a, set, cellSetOptions{Op: "optimisation_save", KeepRefusals: 50, Recalc: recalcBackground,
		FireGridChange: true, Audit: meta})
	if err != nil {
		h.writeCellSetErr(w, err, "some values cannot be written (a lock or an access rule); nothing was saved")
		return
	}
	app := map[string]any{"at": time.Now().UTC(), "by": a.UserID, "cells": out.Cells, "metric_id": res.Decisions.MetricID,
		"plan_status": res.Status, "data_changed_since_read": checkedWord(changed, checkErr)}
	for k, v := range run {
		app[k] = v
	}
	if raw, err := json.Marshal(app); err == nil {
		if err := services.NewStore(h.db.For(ctx)).AddApplication(ctx, job.ID, raw); err != nil {
			h.log.Error().Err(err).Str("job", job.ID).Msg("a saved plan's record on its run could not be written")
		}
	}
	jsonOK(w, map[string]any{"cells": out.Cells, "recalculating": out.Recalculating, "job_id": job.ID, "status": res.Status,
		"data_changed": changed, "data_changed_warning": warning, "run": run})
}

// optimisationWidgetPlan is GET .../optimisation/runs/{jobId}/plan: what
// the run's decision cells hold now, as the caller sees them, so the widget
// shows the plan in the model beside the one the run made and follows every
// change to it (a save, a value typed elsewhere).
func (h *handler) optimisationWidgetPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, ow, job := h.ownOptimisationRun(w, r)
	if job == nil {
		return
	}
	var res optimiseResult
	if job.Status != services.StatusSucceeded || json.Unmarshal(job.Result, &res) != nil || len(res.Decisions.Cells) == 0 {
		jsonOK(w, map[string]any{"values": []any{}})
		return
	}
	cells := make([]cellBatchCell, 0, len(res.Decisions.Cells))
	for _, c := range res.Decisions.Cells {
		codes := map[string]string{res.Time.DimensionID: c.Period}
		for k, v := range c.Key {
			codes[k] = v
		}
		cells = append(cells, cellBatchCell{MetricID: res.Decisions.MetricID, DimCodes: codes})
	}
	fw := *ow.base
	fw.RevisionID = job.RevisionID
	if in, err := services.ParseOptimiseInput(job.Input); err == nil {
		fw.GridID = in.GridID
	}
	hold, err := h.personHold(ctx, a, &fw)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	current, _, dims, err := h.cellValues(hold, res.Decisions.MetricID, cells)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	values := make([]map[string]any, 0, len(cells))
	for i, c := range res.Decisions.Cells {
		row := map[string]any{"key": c.Key, "period": c.Period, "value": nil}
		if v, ok := current[destCellKey(dims, res.Decisions.MetricID, cells[i].DimCodes)]; ok {
			row["value"] = v
		}
		values = append(values, row)
	}
	jsonOK(w, map[string]any{"values": values})
}

// decodeStrict reads r's JSON body into v, refusing unknown fields.
func decodeStrict(r *http.Request, v any) error {
	raw, err := readLimited(r, 256<<10)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid body: %w", knownFieldsErr(err))
	}
	return nil
}
