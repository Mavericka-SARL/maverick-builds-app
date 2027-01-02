package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// The Forecast widget (MAN-01 to MAN-03, AUT-03; stage 3 of
// docs/ADVISOR_FORECASTING_PLAN.md): a developer places it on a dashboard
// and says what it offers (modeledit.ForecastWidget); whoever may open the
// dashboard chooses from that, runs a forecast as themselves through the
// Forecasting Engine, compares the methods, previews the cells a result
// would fill and saves it there with their own rights. These are the only
// forecasting routes a business user reaches (D10).

// forecastWidget is a Forecast widget as stored.
type forecastWidget struct {
	ID, DashboardID, ModelID, RevisionID, AppID, GridID string
	// Config is nil while the developer has not set the widget up.
	Config *modeledit.ForecastWidget
}

var errForecastWidgetNotFound = errors.New("forecast widget not found")

// loadForecastWidget reads a widget of type forecast.
func (h *handler) loadForecastWidget(ctx context.Context, widgetID string) (*forecastWidget, error) {
	fw, props, err := h.loadServiceWidget(ctx, widgetID, "forecast", errForecastWidgetNotFound)
	if err != nil {
		return nil, err
	}
	if string(props) != "null" {
		var root map[string]json.RawMessage
		if json.Unmarshal(props, &root) == nil && len(root["forecast"]) > 0 && string(root["forecast"]) != "null" {
			cfg, err := modeledit.ParseForecastWidget(props)
			if err != nil {
				return nil, fmt.Errorf("the widget's settings: %w", err)
			}
			fw.Config = cfg
		}
	}
	return fw, nil
}

// loadServiceWidget reads a widget of type wType (forecast, optimisation):
// where it is and its props; notFound when there is none of that type.
func (h *handler) loadServiceWidget(ctx context.Context, widgetID, wType string, notFound error) (*forecastWidget, []byte, error) {
	if _, err := uuid.Parse(widgetID); err != nil {
		return nil, nil, notFound
	}
	fw := &forecastWidget{ID: widgetID}
	var gotType string
	var props []byte
	err := h.db.QueryRow(ctx, `
		SELECT w.widget_type, d.id::text, d.model_id::text, COALESCE(d.revision_id::text, ''), m.application_id::text,
		       COALESCE(w.ref_id, ''), COALESCE(w.widget_props, 'null'::jsonb)
		FROM model.dashboard_widget w
		JOIN model.dashboard_def d ON d.id = w.dashboard_id
		JOIN core.model m ON m.id = d.model_id
		WHERE w.id = $1::uuid`, widgetID).Scan(&gotType, &fw.DashboardID, &fw.ModelID, &fw.RevisionID, &fw.AppID, &fw.GridID, &props)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && gotType != wType) {
		return nil, nil, notFound
	}
	if err != nil {
		return nil, nil, err
	}
	return fw, props, nil
}

// mayOpenDashboard is the rule the dashboard routes apply
// (businessDashboardDetail): the dashboard's model is in the caller's scope,
// and an administrator of the model, a member of a business role the
// dashboard is granted to, or a person in no business role of its workspace
// may open it.
func (h *handler) mayOpenDashboard(ctx context.Context, a *actor, dashID string) bool {
	if !h.dashboardModelInScope(ctx, a, dashID) {
		return false
	}
	if h.dashboardAdminBypass(ctx, a, h.dashboardModel(ctx, dashID)) {
		return true
	}
	var allowed bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM model.dashboard_def dd
			WHERE dd.id = $1::uuid
			  AND (
			      EXISTS (
			          SELECT 1 FROM identity.business_role_member brm
			          JOIN identity.business_role_dashboard brd ON brd.role_id = brm.role_id
			          WHERE brm.user_id = $2::uuid AND brd.dashboard_id = dd.id
			      )
			      OR NOT EXISTS (
			          SELECT 1 FROM identity.business_role_member brm2
			          JOIN identity.business_role br ON br.id = brm2.role_id
			          JOIN core.workspace w ON w.id = br.workspace_id
			          JOIN core.application app ON app.workspace_id = w.id
			                                    OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
			          JOIN core.model m ON m.application_id = app.id
			          WHERE brm2.user_id = $2::uuid AND m.id = dd.model_id
			      )
			  )
		)`, dashID, a.UserID).Scan(&allowed); err != nil {
		return false
	}
	return allowed
}

// openForecastWidget answers for a route of a Forecast widget: the caller,
// and the widget they may open; nil once answered.
func (h *handler) openForecastWidget(w http.ResponseWriter, r *http.Request) (*actor, *forecastWidget) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return nil, nil
	}
	fw, err := h.loadForecastWidget(ctx, r.PathValue("id"))
	if errors.Is(err, errForecastWidgetNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return nil, nil
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, nil
	}
	if !h.mayOpenDashboard(ctx, a, fw.DashboardID) {
		jsonErr(w, errForecastWidgetNotFound, http.StatusNotFound)
		return nil, nil
	}
	return a, fw
}

// ── the developer's settings ────────────────────────────────────────────────

// checkForecastWidget checks a Forecast widget's settings against its grid
// when the developer saves them. Settings not given yet pass: the widget
// says it is not set up.
func (h *handler) checkForecastWidget(ctx context.Context, gridID string, props json.RawMessage) error {
	if len(props) == 0 || string(props) == "null" {
		return nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(props, &root); err != nil {
		return fmt.Errorf("widget_props is not a JSON object: %w", err)
	}
	if len(root["forecast"]) == 0 || string(root["forecast"]) == "null" {
		return nil
	}
	cfg, err := modeledit.ParseForecastWidget(props)
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(gridID); err != nil {
		return errors.New("a Forecast widget names the grid it forecasts from (ref_id)")
	}
	var modelID, revisionID string
	if err := h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text, '') FROM model.grid_def WHERE id = $1::uuid`, gridID).
		Scan(&modelID, &revisionID); err != nil {
		return errors.New("the Forecast widget's grid does not exist")
	}
	gridMetrics, err := queryStringSet(ctx, h, `SELECT metric_id::text FROM model.grid_metric WHERE grid_id = $1::uuid`, gridID)
	if err != nil {
		return err
	}
	gridDims := map[string]string{} // id → dimension_type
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
	for _, m := range cfg.MetricIDs {
		if !gridMetrics[m] {
			return fmt.Errorf("metric %s is not on the widget's grid", m)
		}
	}
	for _, f := range cfg.Features {
		if !gridMetrics[f.MetricID] {
			return fmt.Errorf("feature %s is not a metric of the widget's grid", f.MetricID)
		}
	}
	timeDim := cfg.TimeDimensionID
	if timeDim == "" {
		for id, typ := range gridDims {
			if typ == "time" {
				if timeDim != "" {
					return errors.New("the grid has two time dimensions: name the one forecast along (time_dimension_id)")
				}
				timeDim = id
			}
		}
	}
	if gridDims[timeDim] != "time" {
		return errors.New("a Forecast widget forecasts along a time dimension of its grid")
	}
	for _, d := range cfg.FilterDimensionIDs {
		if _, ok := gridDims[d]; !ok || d == timeDim {
			return fmt.Errorf("filter dimension %s is not a dimension of the grid, other than time", d)
		}
	}
	codesOf := func(dimID string) (map[string]bool, error) {
		return queryStringSet(ctx, h, `SELECT code FROM model.dimension_member WHERE dimension_id = $1::uuid`, dimID)
	}
	for d, codes := range cfg.DefaultFilters {
		known, err := codesOf(d)
		if err != nil {
			return err
		}
		for _, c := range codes {
			if !known[c] {
				return fmt.Errorf("default filter %q is not a member of its dimension", c)
			}
		}
	}
	if cfg.HistoryFrom != "" {
		known, err := codesOf(timeDim)
		if err != nil {
			return err
		}
		if !known[cfg.HistoryFrom] {
			return fmt.Errorf("history_from %q is not a period of the time dimension", cfg.HistoryFrom)
		}
	}
	// Destinations: an input metric of the same revision whose dimensions
	// are the forecast's own (its metric's, the time dimension included) and
	// the fixed members', each fixed member a member of its dimension.
	for _, d := range cfg.Destinations {
		var isInput bool
		var destModel, destRevision string
		if err := h.db.QueryRow(ctx, `SELECT is_input, model_id::text, COALESCE(revision_id::text, '') FROM model.metric_def WHERE id = $1::uuid`,
			d.MetricID).Scan(&isInput, &destModel, &destRevision); err != nil {
			return fmt.Errorf("destination %q: its metric does not exist", d.Label)
		}
		if destModel != modelID || (revisionID != "" && destRevision != "" && destRevision != revisionID) {
			return fmt.Errorf("destination %q: its metric is not in the widget's model and revision", d.Label)
		}
		if !isInput {
			return fmt.Errorf("destination %q: a forecast is saved into an input metric, and this one is calculated", d.Label)
		}
		_, srcDims, err := h.metricOwnDimensions(ctx, d.SourceMetricID)
		if err != nil {
			return err
		}
		_, destDims, err := h.metricOwnDimensions(ctx, d.MetricID)
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for id := range srcDims {
			want[id] = true
		}
		for id, code := range d.FixedMembers {
			if want[id] {
				return fmt.Errorf("destination %q fixes a member of a dimension the forecast is broken down by", d.Label)
			}
			want[id] = true
			known, err := codesOf(id)
			if err != nil {
				return err
			}
			if !known[code] {
				return fmt.Errorf("destination %q: %q is not a member of its dimension", d.Label, code)
			}
		}
		if !want[timeDim] || len(want) != len(destDims) {
			return fmt.Errorf("destination %q: its metric's dimensions must be the forecast's and the fixed members' (%d), not %d", d.Label, len(want), len(destDims))
		}
		for id := range destDims {
			if !want[id] {
				return fmt.Errorf("destination %q: its metric has a dimension the forecast and the fixed members do not give", d.Label)
			}
		}
	}
	// Accuracy figures: an existing input metric of the same revision whose
	// dimensions are the forecast's own but time, and the fixed members'; it
	// may also run along time (a figure is then kept at the data cutoff).
	// Which figures there are is the engine's library's to say.
	var accuracyLib *services.RunningCatalogueSet
	if len(cfg.Accuracy) > 0 {
		if accuracyLib = h.knownLibrary(ctx); accuracyLib == nil {
			return errLibraryUnknown
		}
	}
	for i, a := range cfg.Accuracy {
		what := fmt.Sprintf("accuracy %d (%s)", i+1, strings.ToUpper(a.KPI))
		if !accuracyLib.HasAccuracy(a.KPI) {
			return fmt.Errorf("%s: the backtest scores no such figure (it scores %s)", what, strings.Join(accuracyLib.AccuracyIDs(), ", "))
		}
		var isInput bool
		var destModel, destRevision string
		if err := h.db.QueryRow(ctx, `SELECT is_input, model_id::text, COALESCE(revision_id::text, '') FROM model.metric_def WHERE id = $1::uuid`,
			a.MetricID).Scan(&isInput, &destModel, &destRevision); err != nil {
			return fmt.Errorf("%s: its metric does not exist", what)
		}
		if destModel != modelID || (revisionID != "" && destRevision != "" && destRevision != revisionID) {
			return fmt.Errorf("%s: its metric is not in the widget's model and revision", what)
		}
		if !isInput {
			return fmt.Errorf("%s: a figure is saved into an input metric, and this one is calculated", what)
		}
		_, srcDims, err := h.metricOwnDimensions(ctx, a.SourceMetricID)
		if err != nil {
			return err
		}
		_, destDims, err := h.metricOwnDimensions(ctx, a.MetricID)
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for id := range srcDims {
			if id != timeDim {
				want[id] = true
			}
		}
		for id, code := range a.FixedMembers {
			if want[id] || id == timeDim {
				return fmt.Errorf("%s fixes a member of a dimension the forecast is broken down by", what)
			}
			want[id] = true
			known, err := codesOf(id)
			if err != nil {
				return err
			}
			if !known[code] {
				return fmt.Errorf("%s: %q is not a member of its dimension", what, code)
			}
		}
		for id := range destDims {
			if !want[id] && id != timeDim {
				return fmt.Errorf("%s: its metric has a dimension the forecast and the fixed members do not give", what)
			}
		}
		for id := range want {
			if _, ok := destDims[id]; !ok {
				return fmt.Errorf("%s: its metric lacks a dimension the forecast is broken down by", what)
			}
		}
	}
	if h.services != nil {
		var modelID string
		_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.grid_def WHERE id = $1::uuid`, gridID).Scan(&modelID)
		if err := h.checkTenantMethods(ctx, h.customerOfModel(ctx, modelID), cfg.MethodIDs); err != nil {
			return err
		}
		if cat, ok := h.services.catalogue(ctx, services.Forecasting, modelID); ok {
			in := services.ForecastInput{Methods: cfg.MethodIDs}
			if cfg.Reconcile != "" {
				in.Reconcile = &services.ForecastReconcile{Method: cfg.Reconcile}
			}
			if err := in.CheckMethods(cat); err != nil {
				return err
			}
		}
	}
	return nil
}

func queryStringSet(ctx context.Context, h *handler, sql string, arg any) (map[string]bool, error) {
	rows, err := h.db.Query(ctx, sql, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out[s] = true
	}
	return out, rows.Err()
}

// ── reading as the person ───────────────────────────────────────────────────

// personHold is a stand-in for a held job, so the services' reads can be
// made as the person calling a widget's route: their access rules apply,
// as they do to the engine's own reads of their job.
func (h *handler) personHold(ctx context.Context, a *actor, fw *forecastWidget) (heldJob, error) {
	var sub string
	err := h.db.QueryRow(ctx, `SELECT COALESCE(keycloak_sub, '') FROM identity.user WHERE id = $1::uuid AND NOT stand_in`, a.UserID).Scan(&sub)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sub == "") {
		return heldJob{}, &statusError{status: http.StatusForbidden, msg: "a forecast runs as a person of this workspace: your account is not one here"}
	}
	if err != nil {
		return heldJob{}, err
	}
	return heldJob{ctx: ctx, grant: services.Grant{AppID: fw.AppID, ModelID: fw.ModelID, RevisionID: fw.RevisionID},
		job: &services.Job{Subject: sub}}, nil
}

// gridAsPerson is the grid's description as the person sees it: hidden
// members and metrics are absent.
func (h *handler) gridAsPerson(hj heldJob, gridID string) (services.GridDesc, error) {
	var desc services.GridDesc
	resp, err := h.services.readAs(hj, url.Values{"grid_def_id": {gridID}, "meta_only": {"1"}, "fields": {"grid"}}, "")
	if err != nil {
		return desc, err
	}
	if resp.Status != http.StatusOK {
		return desc, readStatusErr(resp)
	}
	return desc, json.Unmarshal(resp.Body, &desc)
}

// ── setup, runs and history ─────────────────────────────────────────────────

type forecastWidgetMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
	Intervals   string `json:"intervals,omitempty"`
	Covariates  bool   `json:"covariates"`
}

// offeredMethods are the widget's methods that the running engine offers
// and the model has on; with none named, every such method.
func (h *handler) offeredMethods(ctx context.Context, fw *forecastWidget) ([]forecastWidgetMethod, *forecastWidgetMethod, error) {
	out := []forecastWidgetMethod{}
	if h.services == nil {
		return out, nil, nil
	}
	cats, err := h.services.presence.Catalogues(ctx, services.Forecasting)
	if err == nil && len(cats) == 0 && lastKnownLibrary(ctx) {
		// A forecast that waits for a stopped engine is checked against the
		// library its workers had last.
		cats, err = h.services.presence.LastCatalogues(ctx, services.Forecasting)
	}
	if err != nil || len(cats) == 0 {
		return out, nil, err
	}
	var cat struct {
		Methods []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Category     string `json:"category"`
			Description  string `json:"description"`
			Version      string `json:"version"`
			Capabilities struct {
				Intervals  string `json:"intervals"`
				Covariates bool   `json:"covariates"`
			} `json:"capabilities"`
		} `json:"methods"`
		Reconciliation []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Version     string `json:"version"`
		} `json:"reconciliation"`
	}
	lib := h.withRemote(ctx, fw.ModelID, services.Merged(cats))
	if err := json.Unmarshal(lib, &cat); err != nil {
		return out, nil, err
	}
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), fw.ModelID, services.Forecasting)
	if err != nil {
		return out, nil, err
	}
	set := services.NewRunningCatalogueSet(lib)
	usable := func(id string) bool {
		return services.CheckMethodSettings([]string{id}, "", settings, set) == nil
	}
	offered := map[string]bool{}
	for _, id := range fw.Config.MethodIDs {
		offered[id] = true
	}
	for _, m := range cat.Methods {
		if (len(offered) > 0 && !offered[m.ID]) || !usable(m.ID) {
			continue
		}
		out = append(out, forecastWidgetMethod{ID: m.ID, Name: m.Name, Category: m.Category, Description: m.Description,
			Version: m.Version, Intervals: m.Capabilities.Intervals, Covariates: m.Capabilities.Covariates})
	}
	var rec *forecastWidgetMethod
	if fw.Config.Reconcile != "" && usable(fw.Config.Reconcile) {
		for _, r := range cat.Reconciliation {
			if r.ID == fw.Config.Reconcile {
				rec = &forecastWidgetMethod{ID: r.ID, Name: r.Name, Description: r.Description, Version: r.Version, Category: "reconciliation"}
			}
		}
	}
	return out, rec, nil
}

// forecastWidgetSetup is GET /api/dashboard-widgets/{id}/forecast: what the
// widget offers this person, the members they may filter by, and the state
// of the Forecasting Engine.
func (h *handler) forecastWidgetSetup(w http.ResponseWriter, r *http.Request) {
	a, fw := h.openForecastWidget(w, r)
	if fw == nil {
		return
	}
	ctx := r.Context()
	out := map[string]any{"widget_id": fw.ID, "model_id": fw.ModelID, "revision_id": fw.RevisionID,
		"service_status": h.services.statusOrNone(r, services.Forecasting), "configured": fw.Config != nil}
	if fw.Config == nil || h.services == nil {
		jsonOK(w, out)
		return
	}
	cfg := fw.Config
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
	metricByID := map[string]services.DescMetric{}
	for _, m := range desc.Metrics {
		metricByID[m.ID] = m
	}
	label := func(m services.DescMetric) string {
		if m.Label != "" {
			return m.Label
		}
		return m.Name
	}
	formatIDs := append([]string{}, cfg.MetricIDs...)
	for _, d := range cfg.Destinations {
		formatIDs = append(formatIDs, d.MetricID)
	}
	formats := h.metricFormats(ctx, fw.ModelID, formatIDs)
	var metrics []map[string]any
	for _, id := range cfg.MetricIDs {
		if m, ok := metricByID[id]; ok {
			metrics = append(metrics, map[string]any{"id": m.ID, "label": label(m), "format": m.Format, "value_format": formats[m.ID]})
		}
	}
	dims := map[string]services.DescDim{}
	timeDim := cfg.TimeDimensionID
	for _, d := range desc.Dimensions {
		dims[d.ID] = d
		if timeDim == "" && d.DimensionType == "time" {
			timeDim = d.ID
		}
	}
	periods := []map[string]any{}
	if td, ok := dims[timeDim]; ok {
		ms := append([]services.DescMember(nil), td.Members...)
		sort.SliceStable(ms, func(i, j int) bool { return idx(ms[i].TimeIndex) < idx(ms[j].TimeIndex) })
		for _, m := range ms {
			if m.TimeIndex == nil || m.Formula != "" {
				continue
			}
			p := map[string]any{"code": m.Code, "label": m.Label}
			if m.PeriodStart != nil {
				p["start"] = *m.PeriodStart
			}
			periods = append(periods, p)
		}
	}
	filters := filterChoices(desc, cfg.FilterDimensionIDs, cfg.DefaultFilters)
	methods, rec, err := h.offeredMethods(ctx, fw)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	featureIDs := make([]string, 0, len(cfg.Features))
	for _, f := range cfg.Features {
		featureIDs = append(featureIDs, f.MetricID)
	}
	byMetric, err := h.blankAsZeroMetrics(ctx, fw.ModelID, featureIDs)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var features []map[string]any
	for _, f := range cfg.Features {
		if m, ok := metricByID[f.MetricID]; ok {
			// A metric whose empty cell means none counts blanks as 0,
			// whatever the widget says (migration 227).
			blank := f.Blank
			if byMetric[m.ID] {
				blank = "zero"
			}
			features = append(features, map[string]any{"metric_id": m.ID, "label": label(m), "blank": blank, "blank_by_metric": byMetric[m.ID]})
		}
	}
	var dests []map[string]any
	for i, d := range cfg.Destinations {
		var metricLabel string
		_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, d.MetricID).Scan(&metricLabel)
		dests = append(dests, map[string]any{"index": i, "label": d.Label, "source_metric_id": d.SourceMetricID,
			"metric_id": d.MetricID, "metric_label": metricLabel, "fixed_members": d.FixedMembers, "value_format": formats[d.MetricID]})
	}
	// Whether points may be dragged on the chart (D22), and how many accuracy
	// figures a save writes with each metric's forecast (D20).
	out["allow_adjust"] = cfg.AllowAdjust
	accuracy := map[string]int{}
	for _, a := range cfg.Accuracy {
		accuracy[a.SourceMetricID]++
	}
	out["accuracy"] = accuracy
	out["metrics"] = metrics
	out["time"] = map[string]any{"dimension_id": timeDim, "periods": periods, "history_from": cfg.HistoryFrom}
	// The dimensions a forecast runs by besides time, named as the grid names
	// them: each combination of their members is forecast on its own (owner,
	// 2026-12-30: "series" said nothing to a planner; the widget says "each
	// combination of market and product").
	seriesDims := []string{}
	for _, d := range desc.Dimensions {
		if d.ID != timeDim {
			seriesDims = append(seriesDims, firstNonEmpty(d.Label, d.Name))
		}
	}
	out["series_dimensions"] = seriesDims
	out["filters"] = filters
	out["horizon"] = map[string]any{"default": cfg.Horizon, "max": cfg.MaxHorizon}
	out["methods"] = methods
	out["auto_selection"] = cfg.AutoSelection
	out["levels"] = cfg.Levels
	out["features"] = features
	out["reconcile"] = rec
	out["destinations"] = dests
	jsonOK(w, out)
}

func idx(p *int) int {
	if p == nil {
		return 1 << 30
	}
	return *p
}

// forecastRunReq is a person's choices in a Forecast widget.
type forecastRunReq struct {
	MetricID    string              `json:"metric_id"`
	Filters     map[string][]string `json:"filters,omitempty"`
	HistoryFrom string              `json:"history_from,omitempty"`
	Horizon     int                 `json:"horizon"`
	Methods     []string            `json:"methods,omitempty"`
	// Selection: auto (each series its best method by backtest, the widget
	// allowing), best_overall, or fixed (one method).
	Selection string   `json:"selection,omitempty"`
	Features  []string `json:"features,omitempty"`
	Reconcile bool     `json:"reconcile,omitempty"`
}

// forecastInputFor turns a person's choices into the engine's request,
// within what the widget offers. Members are checked against what the
// person may see; their reads are checked again as they run.
func (h *handler) forecastInputFor(ctx context.Context, a *actor, fw *forecastWidget, req forecastRunReq) (*services.ForecastInput, error) {
	cfg := fw.Config
	bad := func(format string, args ...any) error {
		return &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	if !containsString(cfg.MetricIDs, req.MetricID) {
		return nil, bad("the widget does not offer that metric")
	}
	if req.Horizon < 1 || req.Horizon > cfg.MaxHorizon {
		return nil, bad("forecast 1 to %d periods ahead", cfg.MaxHorizon)
	}
	hj, err := h.personHold(ctx, a, fw)
	if err != nil {
		return nil, err
	}
	desc, err := h.gridAsPerson(hj, fw.GridID)
	if err != nil {
		return nil, err
	}
	visible := map[string]map[string]bool{}
	timeDim := cfg.TimeDimensionID
	order := map[string]int{}
	for _, d := range desc.Dimensions {
		visible[d.ID] = map[string]bool{}
		for _, m := range d.Members {
			visible[d.ID][m.Code] = true
			if m.TimeIndex != nil {
				order[m.Code] = *m.TimeIndex
			}
		}
		if timeDim == "" && d.DimensionType == "time" {
			timeDim = d.ID
		}
	}
	seenMetric := false
	for _, m := range desc.Metrics {
		seenMetric = seenMetric || m.ID == req.MetricID
	}
	if !seenMetric {
		return nil, bad("that metric is hidden from you")
	}
	for dim, codes := range req.Filters {
		if !containsString(cfg.FilterDimensionIDs, dim) {
			return nil, bad("the widget does not filter by dimension %s", dim)
		}
		if len(codes) == 0 {
			return nil, bad("a filter names at least one member")
		}
		for _, c := range codes {
			if !visible[dim][c] {
				return nil, bad("%q is not a member you may see", c)
			}
		}
	}
	from := req.HistoryFrom
	if from == "" {
		from = cfg.HistoryFrom
	}
	if from != "" {
		if _, ok := order[from]; !ok {
			return nil, bad("%q is not a period you may see", from)
		}
		if cfg.HistoryFrom != "" && order[from] < order[cfg.HistoryFrom] {
			return nil, bad("the history starts at %s at the earliest", cfg.HistoryFrom)
		}
	}
	methods, rec, err := h.offeredMethods(ctx, fw)
	if err != nil {
		return nil, err
	}
	offered := map[string]bool{}
	var all []string
	for _, m := range methods {
		offered[m.ID] = true
		all = append(all, m.ID)
	}
	in := &services.ForecastInput{
		Target:  services.ForecastTarget{GridID: fw.GridID, MetricID: req.MetricID, TimeDimensionID: cfg.TimeDimensionID, Filters: req.Filters},
		Horizon: req.Horizon, Levels: cfg.Levels,
	}
	if from != "" {
		in.History = &services.ForecastHistory{From: from}
	}
	if cfg.HistoryTo == "previous_period" {
		to, err := previousPeriod(desc, timeDim, time.Now())
		if err != nil {
			return nil, bad("%v", err)
		}
		if in.History == nil {
			in.History = &services.ForecastHistory{}
		}
		in.History.To = to
	}
	if cfg.ValidationWindows != nil {
		in.Validation = &services.ForecastValidation{Windows: cfg.ValidationWindows}
	}
	for _, m := range req.Methods {
		if !offered[m] {
			return nil, bad("algorithm %q is not offered here", m)
		}
	}
	switch req.Selection {
	case "", "auto":
		if !cfg.AutoSelection {
			return nil, bad("choose an algorithm: this widget does not select one for you")
		}
		in.Selection = "per_series"
		in.Methods = req.Methods
		if len(in.Methods) == 0 {
			in.Methods = all
		}
	case "best_overall":
		if !cfg.AutoSelection {
			return nil, bad("choose an algorithm: this widget does not select one for you")
		}
		in.Selection = "best_overall"
		in.Methods = req.Methods
		if len(in.Methods) == 0 {
			in.Methods = all
		}
	case "fixed":
		if len(req.Methods) != 1 {
			return nil, bad("choose one algorithm")
		}
		in.Selection, in.Methods = "fixed", req.Methods
	default:
		return nil, bad("selection is auto, best_overall or fixed")
	}
	if len(in.Methods) == 0 {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: "this server offers none of this widget's algorithms now"}
	}
	for _, f := range req.Features {
		var blank string
		ok := false
		for _, wf := range cfg.Features {
			if wf.MetricID == f {
				ok, blank = true, wf.Blank
			}
		}
		if !ok {
			return nil, bad("the widget does not offer that feature")
		}
		in.Features = append(in.Features, services.ForecastFeature{MetricID: f, Blank: blank})
	}
	if req.Reconcile {
		if rec == nil {
			return nil, bad("the widget does not reconcile forecasts")
		}
		in.Reconcile = &services.ForecastReconcile{Method: rec.ID}
	}
	return in, in.Check()
}

// forecastWidgetRuns is GET and POST /api/dashboard-widgets/{id}/forecast/runs:
// the person's own forecast runs in this model, and a new one.
func (h *handler) forecastWidgetRuns(w http.ResponseWriter, r *http.Request) {
	a, fw := h.openForecastWidget(w, r)
	if fw == nil {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		jobs, err := services.NewStore(h.db.For(ctx)).ListStartedBy(ctx, services.Forecasting, "forecast", fw.ModelID, a.UserID, "", 20)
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
	if fw.Config == nil {
		jsonErr(w, errors.New("this Forecast widget is not set up yet"), http.StatusConflict)
		return
	}
	var req forecastRunReq
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKeyRe.MatchString(key) {
		jsonErr(w, errors.New("Idempotency-Key is 1 to 200 letters, digits and . _ : -"), http.StatusBadRequest)
		return
	}
	if h.services == nil {
		jsonErr(w, errors.New(serviceNames[services.Forecasting]+" is not installed on this platform. Nothing was started."), http.StatusServiceUnavailable)
		return
	}
	in, err := h.forecastInputFor(ctx, a, fw, req)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	if err := h.checkForecastMethodSettings(ctx, fw.ModelID, in); err != nil {
		writeStatusErr(w, err)
		return
	}
	if err := h.applyMetricBlankRules(ctx, fw.ModelID, in); err != nil {
		writeStatusErr(w, err)
		return
	}
	raw, err := json.Marshal(in)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	job, err := h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "forecast",
		ApplicationID: fw.AppID, ModelID: fw.ModelID, RevisionID: fw.RevisionID, TriggerType: "widget", Input: raw,
		IdempotencyKey: key, SourceWidgetID: fw.ID}, false)
	h.answerEnqueued(w, r, job, err)
}

// answerEnqueued answers a started job: 201, 200 for one asked again with
// its key, 503 with the service's state when it cannot run now.
func (h *handler) answerEnqueued(w http.ResponseWriter, r *http.Request, job *services.Job, err error) {
	var unavailable errServiceUnavailable
	switch {
	case errors.As(err, &unavailable):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": unavailable.Error(), "code": "service_" + unavailable.st.State,
			"service_status": unavailable.st})
		return
	case err != nil:
		writeStatusErr(w, err)
		return
	}
	status := http.StatusCreated
	if job.Reused {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(forecastJobAnswer{Job: job, Service: h.services.Status(r.Context(), services.Forecasting)})
}

// ownForecastRun loads the person's own run of the widget's model; nil once
// answered.
func (h *handler) ownForecastRun(w http.ResponseWriter, r *http.Request) (*actor, *forecastWidget, *services.Job) {
	a, fw := h.openForecastWidget(w, r)
	if fw == nil {
		return nil, nil, nil
	}
	job := h.ownWidgetJob(w, r, a, fw, "forecast")
	if job == nil {
		return nil, nil, nil
	}
	return a, fw, job
}

// ownWidgetJob loads the person's own job of kind, started from a widget of
// fw's model; nil once answered.
func (h *handler) ownWidgetJob(w http.ResponseWriter, r *http.Request, a *actor, fw *forecastWidget, kind string) *services.Job {
	ctx := r.Context()
	jobID := r.PathValue("jobId")
	if _, err := uuid.Parse(jobID); err != nil {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil
	}
	job, err := services.NewStore(h.db.For(ctx)).Get(ctx, jobID)
	if errors.Is(err, services.ErrNotFound) || (err == nil && (job.Service != services.Forecasting || job.Kind != kind ||
		job.ModelID != fw.ModelID || job.RequestedBy != a.UserID || job.SourceWidgetID == "")) {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil
	}
	return job
}

// forecastWidgetRun is GET /api/dashboard-widgets/{id}/forecast/runs/{jobId}.
func (h *handler) forecastWidgetRun(w http.ResponseWriter, r *http.Request) {
	_, _, job := h.ownForecastRun(w, r)
	if job == nil {
		return
	}
	jsonOK(w, forecastJobAnswer{Job: job, Service: h.services.statusOrNone(r, services.Forecasting)})
}

// forecastWidgetRunCancel is POST .../runs/{jobId}/cancel.
func (h *handler) forecastWidgetRunCancel(w http.ResponseWriter, r *http.Request) {
	_, _, job := h.ownForecastRun(w, r)
	if job == nil {
		return
	}
	if services.Final(job.Status) {
		jsonErr(w, fmt.Errorf("the forecast has finished already (%s)", job.Status), http.StatusConflict)
		return
	}
	job, err := services.NewStore(h.db.For(r.Context())).Cancel(r.Context(), job.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, job)
}

// applyMetricBlankRules counts a feature's blank cells as 0 where its
// metric says an empty cell means none (migration 227), whatever asked for
// the forecast: a widget, a rule, a workflow step, the API or the AI Advisor.
func (h *handler) applyMetricBlankRules(ctx context.Context, modelID string, in *services.ForecastInput) error {
	if len(in.Features) == 0 {
		return nil
	}
	ids := make([]string, len(in.Features))
	for i, f := range in.Features {
		ids[i] = f.MetricID
	}
	zero, err := h.blankAsZeroMetrics(ctx, modelID, ids)
	if err != nil {
		return err
	}
	for i := range in.Features {
		if zero[in.Features[i].MetricID] {
			in.Features[i].Blank = "zero"
		}
	}
	return nil
}

// blankAsZeroMetrics are those of ids that are inputs of modelID whose
// empty cell means none (migration 227).
func (h *handler) blankAsZeroMetrics(ctx context.Context, modelID string, ids []string) (map[string]bool, error) {
	zero := map[string]bool{}
	if len(ids) == 0 {
		return zero, nil
	}
	rows, err := h.db.For(ctx).Query(ctx, `SELECT id::text FROM model.metric_def
		WHERE model_id = $1::uuid AND id::text = ANY($2::text[]) AND is_input AND blank_as_zero`, modelID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		zero[id] = true
	}
	return zero, rows.Err()
}

// checkForecastMethodSettings refuses a request naming a method the model
// turned off, or pinned to a version the running engine does not offer.
func (h *handler) checkForecastMethodSettings(ctx context.Context, modelID string, in *services.ForecastInput) error {
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return err
	}
	// With no setting at all, a built-in method is on and a remote one off
	// (services.CheckMethodSettings).
	var set *services.RunningCatalogueSet
	if h.services != nil {
		if cats, err := h.services.presence.Catalogues(ctx, services.Forecasting); err == nil && len(cats) > 0 {
			set = services.NewRunningCatalogueSet(h.withRemote(ctx, modelID, services.Merged(cats)))
		}
	}
	rec := ""
	if in.Reconcile != nil {
		rec = in.Reconcile.Method
	}
	if err := services.CheckMethodSettings(in.Methods, rec, settings, set); err != nil {
		return &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	return nil
}

// previousPeriod is the period before the one now falls in, among timeDim's
// periods (the leaves with a start date) in desc: what "learn up to the
// previous period" means for a run made now (D21).
func previousPeriod(desc services.GridDesc, timeDim string, now time.Time) (string, error) {
	type period struct{ code, start string }
	var all []period
	for _, d := range desc.Dimensions {
		if d.ID != timeDim {
			continue
		}
		parents := map[string]bool{}
		for _, m := range d.Members {
			if m.ParentCode != "" {
				parents[m.ParentCode] = true
			}
		}
		for _, m := range d.Members {
			if m.PeriodStart != nil && *m.PeriodStart != "" && !parents[m.Code] {
				all = append(all, period{m.Code, *m.PeriodStart})
			}
		}
	}
	if len(all) == 0 {
		return "", errors.New("the time dimension's periods have no start dates, so the period before the run's cannot be worked out")
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	today := now.UTC().Format("2006-01-02")
	current := -1
	for i, p := range all {
		if p.start <= today {
			current = i
		}
	}
	if current < 0 {
		return "", fmt.Errorf("no period before the one %s falls in", today)
	}
	// Past the model's last period by more than a period's length (the
	// periods' typical gap): the last one is already before today's.
	if current == len(all)-1 && len(all) > 1 {
		gaps := make([]float64, 0, len(all)-1)
		for i := 1; i < len(all); i++ {
			a, err1 := time.Parse("2006-01-02", all[i-1].start[:min(10, len(all[i-1].start))])
			b, err2 := time.Parse("2006-01-02", all[i].start[:min(10, len(all[i].start))])
			if err1 == nil && err2 == nil {
				gaps = append(gaps, b.Sub(a).Hours())
			}
		}
		if len(gaps) > 0 {
			sort.Float64s(gaps)
			last, err := time.Parse("2006-01-02", all[current].start[:min(10, len(all[current].start))])
			if err == nil && now.UTC().Sub(last).Hours() >= gaps[len(gaps)/2] {
				return all[current].code, nil
			}
		}
	}
	if current < 1 {
		return "", fmt.Errorf("no period before the one %s falls in", today)
	}
	return all[current-1].code, nil
}

// metricFormat is how a metric's values are written, as grids write them
// (PlanningGrid's fmtMetric): its format, decimals and currency symbol, and
// whether its model holds percentages as fractions (0.25 for 25%).
type metricFormat struct {
	Format          string `json:"format"`
	FormatDecimals  int    `json:"format_decimals"`
	FormatCurrency  string `json:"format_currency,omitempty"`
	PercentFraction bool   `json:"percent_fraction,omitempty"`
}

// metricFormats are the formats of ids in modelID (owner, 2026-12-30: the
// widgets wrote every value as a plain number, a currency or a percentage
// metric's included).
func (h *handler) metricFormats(ctx context.Context, modelID string, ids []string) map[string]metricFormat {
	out := map[string]metricFormat{}
	if len(ids) == 0 {
		return out
	}
	fractions := h.percentFractions(ctx, modelID)
	rows, err := h.db.Query(ctx, `SELECT id::text, COALESCE(format, 'number'), COALESCE(format_decimals, 0), COALESCE(format_currency, '')
		FROM model.metric_def WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var f metricFormat
		if rows.Scan(&id, &f.Format, &f.FormatDecimals, &f.FormatCurrency) == nil {
			f.PercentFraction = fractions && f.Format == "percentage"
			out[id] = f
		}
	}
	return out
}
