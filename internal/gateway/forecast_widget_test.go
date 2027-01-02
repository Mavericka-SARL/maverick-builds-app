package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The Forecast widget (stage 3 of docs/ADVISOR_FORECASTING_PLAN.md) on the
// sales demo, as a developer sets it up and business users use it: what it
// offers each person, a run as them, preview and save into the destination
// with their own rights, a result whose data changed after its read checked
// again, warned of and saved as it is (its record says so, when it read the
// data and in what revision), saved settings,
// and no other forecasting route for them.

func (d *serviceDemo) widgetReq(method, path, persona string, body any) (int, map[string]any) {
	d.t.Helper()
	var buf []byte
	if body != nil {
		buf, _ = json.Marshal(body)
	}
	req, _ := http.NewRequestWithContext(context.Background(), method, d.srv.URL+path, bytes.NewReader(buf))
	req.Header.Set("X-Dev-User", persona)
	req.Header.Set("X-App-Id", d.appID)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"raw": string(raw)}
	}
	return resp.StatusCode, out
}

// forecastWidgetDemo places a Forecast widget offering units, filtered by
// geography, saved into target.
func (d *serviceDemo) forecastWidgetDemo(t *testing.T) (widgetID string) {
	t.Helper()
	if status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{
		"worker_id": "fc-1", "version": "test", "wait_seconds": 0, "catalogue": testCatalogue}); status != http.StatusNoContent {
		t.Fatalf("claim: %d %v", status, out)
	}
	dash := d.call("POST", "/api/developer/dashboards", d.dev, map[string]any{"name": "Forecast", "revision_id": d.revID})
	dashID := idOf(dash)
	cfg := func(dest map[string]any) map[string]any {
		return map[string]any{"forecast": map[string]any{
			"metric_ids": []string{d.metric["units"]}, "filter_dimension_ids": []string{d.geoDim},
			"default_filters": map[string][]string{d.geoDim: {"UK"}},
			"horizon":         2, "max_horizon": 4, "method_ids": []string{"seasonal_naive", "auto_ets"}, "auto_selection": true,
			"levels": []int{80}, "destinations": []any{dest},
		}}
	}
	good := map[string]any{"label": "Target", "source_metric_id": d.metric["units"], "metric_id": d.metric["target"]}
	path := "/api/developer/dashboards/" + dashID + "/widgets"
	widget := func(props map[string]any) (int, map[string]any) {
		return d.widgetReq("POST", path, d.dev, map[string]any{"widget_type": "forecast", "ref_id": d.gridID, "widget_props": props,
			"pos_x": 0, "pos_y": 0, "size_w": 800, "size_h": 500})
	}
	// What a developer may not set up.
	for name, dest := range map[string]map[string]any{
		"a calculated destination":                     {"label": "Margin", "source_metric_id": d.metric["units"], "metric_id": d.metric["margin"]},
		"a destination of another metric than offered": {"label": "X", "source_metric_id": d.metric["revenue"], "metric_id": d.metric["target"]},
		"a fixed member of the forecast's own dimension": {"label": "X", "source_metric_id": d.metric["units"], "metric_id": d.metric["target"],
			"fixed_members": map[string]string{d.geoDim: "UK"}},
	} {
		if status, out := widget(cfg(dest)); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, status, out)
		}
	}
	bad := cfg(good)
	bad["forecast"].(map[string]any)["method_ids"] = []string{"prophet"}
	if status, out := widget(bad); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "not offered on this server") {
		t.Errorf("an algorithm this server does not offer: %d %v, want 400", status, out)
	}
	status, out := widget(cfg(good))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("widget: %d %v", status, out)
	}
	return idOf(out)
}

// Requirements: AUT-03, FCT-02, FCT-04, MAN-01, MAN-02, MAN-03
func TestForecastWidget(t *testing.T) {
	d := setupServiceDemo(t)
	widgetID := d.forecastWidgetDemo(t)
	base := "/api/dashboard-widgets/" + widgetID + "/forecast"

	// Wes plans EMEA and reads the Americas; Reed cannot see the Americas.
	d.setAccessRules(d.westRepID, member(d.geo["US"], "read"), member(d.geo["CA"], "read"))
	d.setAccessRules(d.roID, member(d.geo["UK"], "read"), member(d.geo["DE"], "read"), member(d.geo["AMER"], "hidden"))

	// Values are written in their metric's own format (owner, 2026-12-30):
	// the setup carries it, for the forecast metric and each destination.
	if status, out := d.widgetReq("PATCH", "/api/developer/metrics/"+d.metric["target"], d.dev,
		map[string]any{"format": "currency", "format_currency": "€", "format_decimals": 2}); status != http.StatusOK {
		t.Fatalf("Target as euros: %d %v", status, out)
	}
	status, setup := d.widgetReq("GET", base, d.ro, nil)
	if status != http.StatusOK || setup["configured"] != true {
		t.Fatalf("setup as Reed: %d %v", status, setup)
	}
	if vf, _ := setup["metrics"].([]any)[0].(map[string]any)["value_format"].(map[string]any); vf == nil || vf["format"] != "number" {
		t.Errorf("the forecast metric's format: %v", setup["metrics"])
	}
	if vf, _ := setup["destinations"].([]any)[0].(map[string]any)["value_format"].(map[string]any); vf == nil ||
		vf["format"] != "currency" || vf["format_currency"] != "€" || vf["format_decimals"] != float64(2) {
		t.Errorf("the destination's format: %v", setup["destinations"])
	}
	geo := setup["filters"].([]any)[0].(map[string]any)
	for _, m := range geo["members"].([]any) {
		if c := m.(map[string]any)["code"]; c == "US" || c == "CA" || c == "AMER" {
			t.Errorf("Reed is offered %v, which is hidden from him", c)
		}
	}
	if def := geo["default"].([]any); len(def) != 1 || def[0] != "UK" {
		t.Errorf("default filter: %v", def)
	}
	if methods := setup["methods"].([]any); len(methods) != 2 {
		t.Errorf("methods offered: %v", methods)
	}
	if status, out := d.widgetReq("POST", base+"/runs", d.ro, map[string]any{"metric_id": d.metric["units"], "horizon": 2,
		"filters": map[string][]string{d.geoDim: {"US"}}}); status != http.StatusBadRequest {
		t.Errorf("Reed asks for the US: %d %v, want 400", status, out)
	}

	// No other forecasting route for a business user (D10).
	for _, path := range []string{"/api/forecasting/jobs?model_id=" + d.modelID, "/api/forecasting/methods",
		"/api/forecasting/library?model_id=" + d.modelID} {
		if status, _ := d.widgetReq("GET", path, d.westRep, nil); status != http.StatusForbidden {
			t.Errorf("Wes on %s: %d, want 403", path, status)
		}
	}

	// Wes runs a forecast of EMEA's units.
	refused := []map[string]any{
		{"metric_id": d.metric["revenue"], "horizon": 2},
		{"metric_id": d.metric["units"], "horizon": 5},
		{"metric_id": d.metric["units"], "horizon": 2, "methods": []string{"auto_theta"}, "selection": "fixed"},
		{"metric_id": d.metric["units"], "horizon": 2, "filters": map[string][]string{d.prodDim: {"LAPTOP"}}},
	}
	for _, body := range refused {
		if status, out := d.widgetReq("POST", base+"/runs", d.westRep, body); status != http.StatusBadRequest {
			t.Errorf("run %v: %d %v, want 400", body, status, out)
		}
	}
	status, run := d.widgetReq("POST", base+"/runs", d.westRep, map[string]any{"metric_id": d.metric["units"], "horizon": 2,
		"filters": map[string][]string{d.geoDim: {"EMEA"}}})
	if status != http.StatusCreated {
		t.Fatalf("run: %d %v", status, run)
	}
	runID := idOf(run)
	if run["trigger_type"] != "widget" || run["source_widget_id"] != widgetID {
		t.Errorf("run: %v", run)
	}
	if in := run["input"].(map[string]any); in["selection"] != "per_series" || len(in["methods"].([]any)) != 2 {
		t.Errorf("the engine's request: %v", in)
	}
	if status, _ := d.widgetReq("GET", base+"/runs/"+runID, d.eastRep, nil); status != http.StatusNotFound {
		t.Errorf("Eastin reads Wes's run: %d, want 404", status)
	}

	// The engine: it reads as Wes and answers each series it read, Q3 and Q4.
	jobID, grant := d.claim("fc-1")
	if jobID != runID {
		t.Fatalf("claimed %s, want %s", jobID, runID)
	}
	spec := map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"]}, "filters": map[string][]string{d.geoDim: {"EMEA"}}}
	_, read, _ := d.read(jobID, grant, spec)
	series := []any{}
	for _, s := range read.Series {
		if s.Key[d.geoDim] == "US" || s.Key[d.geoDim] == "CA" {
			t.Fatalf("the run read %v outside EMEA", s.Key)
		}
		series = append(series, map[string]any{"key": s.Key, "selected": "auto_ets",
			"forecasts": map[string]any{"auto_ets": map[string]any{"mean": []float64{10, 20}}, "seasonal_naive": map[string]any{"mean": []float64{11, 21}}}})
	}
	if len(series) == 0 {
		t.Fatal("the run read no series")
	}
	result := func(extra ...any) map[string]any {
		return map[string]any{"kind": "forecast",
			"time":       map[string]any{"dimension_id": d.periodDim, "cutoff": "Q2", "periods": []map[string]string{{"code": "Q3"}, {"code": "Q4"}}},
			"series":     append(append([]any{}, series...), extra...),
			"methods":    []map[string]string{{"id": "auto_ets", "version": "test"}, {"id": "seasonal_naive", "version": "test"}},
			"provenance": map[string]any{"read_etag": read.ETag, "engine_version": "test"}}
	}
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": result()}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}

	// Preview, then save, as Wes.
	status, preview := d.widgetReq("POST", base+"/runs/"+runID+"/preview", d.westRep, map[string]any{"destination": 0})
	if status != http.StatusOK || preview["can_save"] != true || preview["data_changed"] != false || preview["data_changed_warning"] != "" {
		t.Fatalf("preview: %d %v", status, preview)
	}
	if want := float64(2 * len(series)); preview["cells"] != want {
		t.Errorf("preview cells %v, want %v", preview["cells"], want)
	}
	status, saved := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{"destination": 0, "method": "seasonal_naive"})
	if status != http.StatusOK {
		t.Fatalf("save: %d %v", status, saved)
	}
	var stored float64
	key := series[0].(map[string]any)["key"].(map[string]string)
	if err := d.pool.QueryRow(context.Background(), `
		SELECT value FROM runtime.fact_input WHERE revision_id = $1::uuid AND metric_id = $2::uuid
		  AND dim_members->>$3 = $4 AND dim_members->>$5 = $6 AND dim_members->>$7 = 'Q4' ORDER BY entered_at DESC LIMIT 1`,
		d.revID, d.metric["target"], d.geoDim, key[d.geoDim], d.prodDim, key[d.prodDim], d.periodDim).Scan(&stored); err != nil || stored != 21 {
		t.Errorf("target at %v Q4 = %v (%v), want the seasonal baseline's 21", key, stored, err)
	}
	// What the destination holds now, per series and period: the save.
	if status, plan := d.widgetReq("GET", base+"/runs/"+runID+"/plan?destination=0", d.westRep, nil); status != http.StatusOK {
		t.Errorf("the plan now: %d %v", status, plan)
	} else {
		found := false
		for _, v := range plan["values"].([]any) {
			row := v.(map[string]any)
			k := row["key"].(map[string]any)
			if k[d.geoDim] == key[d.geoDim] && k[d.prodDim] == key[d.prodDim] && row["period"] == "Q4" {
				found = row["value"] == float64(21)
			}
		}
		if !found || len(plan["values"].([]any)) != 2*len(series) {
			t.Errorf("the plan now: %v", plan)
		}
	}
	if status, _ := d.widgetReq("GET", base+"/runs/"+runID+"/plan?destination=0", d.eastRep, nil); status != http.StatusNotFound {
		t.Errorf("Eastin reads the plan of Wes's run: %d, want 404", status)
	}
	var via, job string
	if err := d.pool.QueryRow(context.Background(), `SELECT metadata->>'via', metadata->>'forecast_job' FROM audit.audit_event
		WHERE metadata->>'forecast_job' = $1 ORDER BY occurred_at DESC LIMIT 1`, runID).Scan(&via, &job); err != nil || via != "forecast" {
		t.Errorf("the save's audit event: via %q job %q (%v)", via, job, err)
	}
	_, after := d.widgetReq("GET", base+"/runs/"+runID, d.westRep, nil)
	if apps, _ := after["applications"].([]any); len(apps) != 1 {
		t.Errorf("the run's record of saves: %v", after["applications"])
	}

	// A value changed in what the forecast learnt from: the result is saved
	// as it is, and says when it read its data and in what revision.
	d.call("POST", "/api/cells", d.dev, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "metric_id": d.metric["units"],
		"dim_codes": map[string]string{d.geoDim: key[d.geoDim], d.prodDim: key[d.prodDim], d.periodDim: "Q1"}, "value": 777})
	status, preview = d.widgetReq("POST", base+"/runs/"+runID+"/preview", d.westRep, map[string]any{"destination": 0})
	warning, _ := preview["data_changed_warning"].(string)
	if status != http.StatusOK || preview["can_save"] != true || preview["data_changed"] != true || !strings.Contains(warning, "has changed since the engine read it at") {
		t.Errorf("preview after a change: %d can_save=%v changed=%v %q", status, preview["can_save"], preview["data_changed"], warning)
	}
	var revName string
	_ = d.pool.QueryRow(context.Background(), `SELECT name FROM model.revision WHERE id = $1::uuid`, d.revID).Scan(&revName)
	if status, out := d.widgetReq("POST", base+"/runs/"+runID+"/save", d.westRep, map[string]any{"destination": 0}); status != http.StatusOK || out["data_changed"] != true {
		t.Errorf("save after a change: %d %v, want it saved with the change told", status, out)
	}
	_, after = d.widgetReq("GET", base+"/runs/"+runID, d.westRep, nil)
	apps, _ := after["applications"].([]any)
	if len(apps) != 2 || after["revision_name"] != revName || after["data_read_at"] == nil || after["finished_at"] == nil {
		t.Fatalf("the run after a second save: %d saves, revision %v, read %v, finished %v", len(apps), after["revision_name"], after["data_read_at"], after["finished_at"])
	}
	if first, second := apps[0].(map[string]any)["data_changed_since_read"], apps[1].(map[string]any)["data_changed_since_read"]; first != "no" || second != "yes" {
		t.Errorf("the saves' records of the check: %v then %v, want no then yes", first, second)
	}
	for _, k := range []string{"run_queued_at", "run_started_at", "data_read_at", "run_finished_at", "revision_id", "revision"} {
		if v, _ := apps[1].(map[string]any)[k].(string); v == "" {
			t.Errorf("the save's record has no %s: %v", k, apps[1])
		}
	}
	var readAt, rev, told string
	if err := d.pool.QueryRow(context.Background(), `SELECT metadata->>'data_read_at', metadata->>'revision', metadata->>'data_changed_since_read' FROM audit.audit_event
		WHERE metadata->>'forecast_job' = $1 ORDER BY occurred_at DESC LIMIT 1`, runID).Scan(&readAt, &rev, &told); err != nil || readAt == "" || rev != revName || told != "yes" {
		t.Errorf("the second save's audit event: read %q revision %q changed %q (%v)", readAt, rev, told, err)
	}

	// A result reaching outside Wes's rights (the US, read-only for him) is
	// refused whole, whoever made it.
	status, run2 := d.widgetReq("POST", base+"/runs", d.westRep, map[string]any{"metric_id": d.metric["units"], "horizon": 2})
	if status != http.StatusCreated {
		t.Fatalf("second run: %d %v", status, run2)
	}
	jobID, grant = d.claim("fc-1")
	_, read, _ = d.read(jobID, grant, map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"]}})
	us := map[string]any{"key": map[string]string{d.geoDim: "US", d.prodDim: "LAPTOP"}, "selected": "auto_ets",
		"forecasts": map[string]any{"auto_ets": map[string]any{"mean": []float64{5, 6}}}}
	r2 := result(us)
	r2["provenance"].(map[string]any)["read_etag"] = read.ETag
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": r2}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	status, preview = d.widgetReq("POST", base+"/runs/"+idOf(run2)+"/preview", d.westRep, map[string]any{"destination": 0})
	if status != http.StatusOK || preview["can_save"] != false || len(preview["refused"].([]any)) == 0 {
		t.Errorf("preview with the US: %d can_save=%v refused=%v", status, preview["can_save"], preview["refused"])
	}
	if status, out := d.widgetReq("POST", base+"/runs/"+idOf(run2)+"/save", d.westRep, map[string]any{"destination": 0}); status != http.StatusUnprocessableEntity {
		t.Errorf("save with the US: %d %v, want 422", status, out)
	}

	// History and saved settings.
	_, hist := d.widgetReq("GET", base+"/runs", d.westRep, nil)
	if runs := hist["runs"].([]any); len(runs) != 2 || runs[0].(map[string]any)["result"] != nil {
		t.Errorf("history: %v", hist)
	}
	settings := map[string]any{"metric_id": d.metric["units"], "horizon": 3, "filters": map[string][]string{d.geoDim: {"DE"}}, "selection": "best_overall"}
	if status, out := d.widgetReq("POST", base+"/presets", d.westRep, map[string]any{"name": "Germany", "settings": settings}); status != http.StatusOK {
		t.Fatalf("save preset: %d %v", status, out)
	}
	_, presets := d.widgetReq("GET", base+"/presets", d.westRep, nil)
	list := presets["presets"].([]any)
	if len(list) != 1 {
		t.Fatalf("presets: %v", presets)
	}
	got := list[0].(map[string]any)["settings"].(map[string]any)
	if got["metric_id"] != d.metric["units"] || got["horizon"] != float64(3) || got["filters"].(map[string]any)[d.geoDim] == nil {
		t.Errorf("preset read back: %v", got)
	}
	if _, others := d.widgetReq("GET", base+"/presets", d.eastRep, nil); len(others["presets"].([]any)) != 0 {
		t.Errorf("Eastin sees Wes's presets: %v", others)
	}
	if status, _ := d.widgetReq("DELETE", base+"/presets/"+list[0].(map[string]any)["id"].(string), d.westRep, nil); status != http.StatusOK {
		t.Errorf("delete preset: %d", status)
	}
}

// Every forecasting route a business user can reach serves a Forecast
// widget (D10): the rest are the developers'.
// Requirements: MAN-01, SEC-01
func TestForecastRoutesForBusinessUsers(t *testing.T) {
	for _, rt := range BuildRoutes() {
		if !strings.Contains(rt.Pattern, "forecast") {
			continue
		}
		widget := strings.HasPrefix(rt.Pattern, "/api/dashboard-widgets/{id}/forecast")
		if widget != (rt.Auth == "any") {
			t.Errorf("%s %s has auth %q: a business user reaches forecasting only through a Forecast widget", rt.Method, rt.Pattern, rt.Auth)
		}
	}
}

// Requirements: LIB-01
func TestForecastLibrarySettings(t *testing.T) {
	d := setupServiceDemo(t)
	d.forecastWidgetDemo(t)
	lib := d.call("GET", "/api/forecasting/library?model_id="+d.modelID, d.dev, nil)
	if n := len(lib["methods"].([]any)); n != 2 {
		t.Fatalf("library methods: %d", n)
	}
	put := func(method string, body map[string]any) (int, map[string]any) {
		return d.widgetReq("PUT", "/api/forecasting/library/"+method+"?model_id="+d.modelID, d.dev, body)
	}
	if status, _ := put("prophet", map[string]any{"enabled": false}); status != http.StatusBadRequest {
		t.Errorf("a method outside the library: %d, want 400", status)
	}
	if status, out := put("auto_ets", map[string]any{"enabled": false}); status != http.StatusOK || out["enabled"] != false {
		t.Fatalf("turn off: %d %v", status, out)
	}
	body := d.forecastBody(d.unitsForecast(map[string]any{"methods": []string{"auto_ets"}}))
	if status, out := d.startForecast(d.dev, "", body); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "turned off") {
		t.Errorf("a turned-off method: %d %v, want 400", status, out)
	}
	if status, _ := put("auto_ets", map[string]any{"enabled": true, "pinned_version": "statsforecast==0.1"}); status != http.StatusOK {
		t.Fatal("pin")
	}
	if status, out := d.startForecast(d.dev, "", body); status != http.StatusBadRequest || !strings.Contains(out["error"].(string), "pinned") {
		t.Errorf("a method pinned to another version: %d %v, want 400", status, out)
	}
	if status, _ := d.widgetReq("PUT", "/api/forecasting/library/auto_ets?model_id="+d.modelID, d.westRep, map[string]any{"enabled": true}); status != http.StatusForbidden {
		t.Errorf("a business user sets the library: %d, want 403", status)
	}
}

// A new revision's copy of a Forecast widget forecasts from that revision:
// its grid, metrics, dimensions and destinations are the copy's own.
func TestForecastWidgetRevisionCopy(t *testing.T) {
	d := setupServiceDemo(t)
	widgetID := d.forecastWidgetDemo(t)
	newRev := idOf(d.call("POST", "/api/developer/revisions", d.dev, map[string]any{"name": "Copy", "source_revision_id": d.revID, "model_id": d.modelID}))
	var ref string
	var props []byte
	if err := d.pool.QueryRow(context.Background(), `
		SELECT w.ref_id, w.widget_props FROM model.dashboard_widget w JOIN model.dashboard_def dd ON dd.id = w.dashboard_id
		WHERE dd.revision_id = $1::uuid AND w.widget_type = 'forecast'`, newRev).Scan(&ref, &props); err != nil {
		t.Fatalf("the copy's widget: %v", err)
	}
	inRev := func(table, id string) bool {
		var ok bool
		_ = d.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM model.`+table+` WHERE id = $1::uuid AND revision_id = $2::uuid)`, id, newRev).Scan(&ok)
		return ok
	}
	if !inRev("grid_def", ref) {
		t.Errorf("the copy forecasts from grid %s, not the new revision's", ref)
	}
	var p struct {
		Forecast struct {
			MetricIDs          []string `json:"metric_ids"`
			FilterDimensionIDs []string `json:"filter_dimension_ids"`
			Destinations       []struct {
				MetricID       string `json:"metric_id"`
				SourceMetricID string `json:"source_metric_id"`
			} `json:"destinations"`
		} `json:"forecast"`
	}
	if err := json.Unmarshal(props, &p); err != nil {
		t.Fatal(err)
	}
	for _, id := range append(p.Forecast.MetricIDs, p.Forecast.Destinations[0].MetricID, p.Forecast.Destinations[0].SourceMetricID) {
		if !inRev("metric_def", id) {
			t.Errorf("metric %s is not the new revision's", id)
		}
	}
	for _, id := range p.Forecast.FilterDimensionIDs {
		if !inRev("dimension_def", id) {
			t.Errorf("dimension %s is not the new revision's", id)
		}
	}
	_ = widgetID
}
