package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// The optional services' connection (services.go), exercised as a worker
// would: claim, read, watch, finish, over the workers' listener, against the
// sales demo model built through the running gateway.

const testForecastingToken = "test-forecasting-token"

type serviceDemo struct {
	*salesDemo
	workers *httptest.Server
	svc     *Services
}

func setupServiceDemo(t *testing.T) *serviceDemo {
	t.Helper()
	return setupServiceDemoWith(t, ServicesConfig{})
}

// setupServiceDemoWith is setupServiceDemo with cfg's limits.
func setupServiceDemoWith(t *testing.T, cfg ServicesConfig) *serviceDemo {
	t.Helper()
	d := setupSalesDemo(t)
	d.seedFacts()
	cfg.ForecastingToken, cfg.SharedSecret = testForecastingToken, "test secret"
	svc := NewServices(cfg)
	// The same database and personas, served by a handler that has the
	// services connected.
	d.srv = httptest.NewServer(NewHandlerWithDeps(logger.New("test"), d.pool, nil, Deps{Services: svc}))
	t.Cleanup(d.srv.Close)
	workers := httptest.NewServer(svc.Handler())
	t.Cleanup(workers.Close)
	return &serviceDemo{salesDemo: d, workers: workers, svc: svc}
}

// worker sends one request to the workers' listener.
func (d *serviceDemo) worker(path, token, grant string, body any) (int, map[string]any) {
	d.t.Helper()
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, d.workers.URL+path, bytes.NewReader(buf))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if grant != "" {
		req.Header.Set("X-Run-Grant", grant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (d *serviceDemo) claim(workerID string) (jobID, grant string) {
	d.t.Helper()
	status, out := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": workerID, "version": "test", "wait_seconds": 2})
	if status != http.StatusOK {
		d.t.Fatalf("claim: %d %v", status, out)
	}
	job, _ := out["job"].(map[string]any)
	return idOf(job), out["grant"].(string)
}

type seriesOut struct {
	ETag   string `json:"etag"`
	Series []struct {
		Metric string            `json:"metric"`
		Key    map[string]string `json:"key"`
		Values []*float64        `json:"values"`
		States []string          `json:"states"`
	} `json:"series"`
	Time struct {
		Periods []struct {
			Code string `json:"code"`
		} `json:"periods"`
	} `json:"time"`
}

func (d *serviceDemo) read(jobID, grant string, spec map[string]any) (int, seriesOut, map[string]any) {
	d.t.Helper()
	buf, _ := json.Marshal(spec)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, d.workers.URL+"/v1/jobs/"+jobID+"/read", bytes.NewReader(buf))
	req.Header.Set("Authorization", "Bearer "+testForecastingToken)
	req.Header.Set("X-Run-Grant", grant)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	var out seriesOut
	var m map[string]any
	_ = json.Unmarshal(raw.Bytes(), &out)
	_ = json.Unmarshal(raw.Bytes(), &m)
	return resp.StatusCode, out, m
}

// gridCells is the grid's own read as persona: cell key → value, and each
// metric's key dimensions.
func (d *serviceDemo) gridCells(persona string) (map[string]float64, map[string][]string) {
	d.t.Helper()
	status, raw := d.req("GET", "/api/grid?grid_def_id="+d.gridID, persona, nil)
	if status != http.StatusOK {
		d.t.Fatalf("grid read: %d %s", status, raw)
	}
	var g struct {
		Cells      map[string]float64 `json:"cells"`
		AllMetrics []struct {
			ID           string   `json:"id"`
			DimensionIDs []string `json:"dimension_ids"`
		} `json:"all_metrics"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		d.t.Fatal(err)
	}
	dims := map[string][]string{}
	for _, m := range g.AllMetrics {
		dims[m.ID] = m.DimensionIDs
	}
	return g.Cells, dims
}

// Requirements: AUT-01, DEP-01, DEP-02, FCT-01
func TestServicesEndToEnd(t *testing.T) {
	d := setupServiceDemo(t)

	// Installed, not yet seen: stopped, and a job is refused, not queued.
	var st map[string]map[string]any
	_, raw := d.req("GET", "/api/services/status", d.westRep, nil)
	_ = json.Unmarshal(raw, &st)
	if st["forecasting"]["state"] != "stopped" || st["advisor"]["state"] != "not_installed" {
		t.Fatalf("status before any worker: %s", raw)
	}
	jobBody := map[string]any{"model_id": d.modelID, "kind": "probe", "input": map[string]any{}}
	if status, raw := d.req("POST", "/api/forecasting/jobs", d.dev, jobBody); status != http.StatusServiceUnavailable || !strings.Contains(string(raw), "service_stopped") {
		t.Fatalf("a job while the engine is stopped: %d %s, want 503 service_stopped", status, raw)
	}
	if status, _ := d.req("POST", "/api/forecasting/jobs", d.westRep, jobBody); status != http.StatusForbidden {
		t.Errorf("a business user started a job through the developer route: %d", status)
	}
	// A worker without the token is refused; one with it is seen.
	if status, _ := d.worker("/v1/claim", "wrong", "", map[string]any{"worker_id": "w1"}); status != http.StatusUnauthorized {
		t.Errorf("claim with a wrong token: %d", status)
	}
	if status, _ := d.worker("/v1/claim", testForecastingToken, "", map[string]any{"worker_id": "w1"}); status != http.StatusNoContent {
		t.Errorf("claim with nothing queued: %d, want 204", status)
	}
	_, raw = d.req("GET", "/api/services/status", d.westRep, nil)
	_ = json.Unmarshal(raw, &st)
	if st["forecasting"]["state"] != "running" {
		t.Fatalf("status after a worker asked for work: %s", raw)
	}

	created := d.call("POST", "/api/forecasting/jobs", d.dev, jobBody)
	if created["status"] != "queued" {
		t.Fatalf("job: %v", created)
	}
	jobID, grant := d.claim("w1")
	if jobID != idOf(created) {
		t.Fatalf("claimed %s, want %s", jobID, idOf(created))
	}

	// G1: every series in one read, with the grid's own values.
	spec := map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"], d.metric["revenue"], d.metric["margin"]}}
	status, got, rawRead := d.read(jobID, grant, spec)
	if status != http.StatusOK {
		t.Fatalf("read: %d %v", status, rawRead)
	}
	cells, dims := d.gridCells(d.dev)
	periods := map[int]string{}
	for i, p := range got.Time.Periods {
		periods[i] = p.Code
	}
	if len(periods) != 4 || periods[0] != "Q1" || periods[3] != "Q4" {
		t.Fatalf("periods %v, want the quarters in order", got.Time.Periods)
	}
	compared := 0
	for _, s := range got.Series {
		for i, v := range s.Values {
			codes := []string{}
			for _, dimID := range dims[s.Metric] {
				if dimID == d.periodDim {
					codes = append(codes, periods[i])
				} else {
					codes = append(codes, s.Key[dimID])
				}
			}
			key := s.Metric + ":" + strings.Join(codes, ":")
			want, has := cells[key]
			switch {
			case v != nil && (!has || *v != want):
				t.Errorf("%s: read %v, grid %v (%v)", key, *v, want, has)
			case v == nil && has:
				t.Errorf("%s: read nothing, grid %v", key, want)
			case v != nil:
				compared++
			}
		}
	}
	gridCount := 0
	for k := range cells {
		for _, m := range []string{"units", "revenue", "margin"} {
			if strings.HasPrefix(k, d.metric[m]+":") {
				gridCount++
			}
		}
	}
	if compared == 0 || compared != gridCount {
		t.Errorf("%d values read, the grid has %d of these metrics", compared, gridCount)
	}

	// Change watch: nothing changed, then a saved value reaches it.
	status, ch := d.worker("/v1/jobs/"+jobID+"/changes", testForecastingToken, grant, map[string]any{"spec": spec, "etag": got.ETag})
	if status != http.StatusOK || ch["changed"] != false {
		t.Fatalf("changes before any write: %d %v", status, ch)
	}
	if status, raw := d.writeCell(d.dev, "units", "UK", "LAPTOP", "Q3", 321); status != http.StatusOK {
		t.Fatalf("write: %d %s", status, raw)
	}
	started := time.Now()
	status, ch = d.worker("/v1/jobs/"+jobID+"/changes", testForecastingToken, grant, map[string]any{"spec": spec, "etag": got.ETag, "wait_seconds": 5})
	if status != http.StatusOK || ch["changed"] != true {
		t.Fatalf("changes after a write in the read: %d %v", status, ch)
	}
	t.Logf("a saved value reached the watch in %v", time.Since(started))
	// Read after write: the saved value is in the next read.
	_, again, _ := d.read(jobID, grant, spec)
	found := false
	for _, s := range again.Series {
		if s.Metric == d.metric["units"] && s.Key[d.geoDim] == "UK" && s.Key[d.prodDim] == "LAPTOP" && s.Values[2] != nil && *s.Values[2] == 321 {
			found = true
		}
	}
	if !found {
		t.Error("the value saved before the read is not in it")
	}

	// The lease is renewed with a fresh grant; a forged or foreign grant
	// opens nothing.
	status, lease := d.worker("/v1/jobs/"+jobID+"/lease", testForecastingToken, grant, map[string]any{"progress": map[string]any{"stage": "fit"}})
	if status != http.StatusOK || lease["cancel"] != false || lease["grant"] == "" {
		t.Fatalf("lease: %d %v", status, lease)
	}
	if status, _ := d.worker("/v1/jobs/"+jobID+"/lease", testForecastingToken, grant+"x", nil); status != http.StatusUnauthorized {
		t.Errorf("a forged grant: %d, want 401", status)
	}
	if status, _ := d.worker("/v1/jobs/00000000-0000-0000-0000-000000000001/read", testForecastingToken, grant, spec); status != http.StatusUnauthorized {
		t.Errorf("a grant used for another job: %d, want 401", status)
	}
	other := map[string]any{"grid_id": "00000000-0000-0000-0000-000000000002", "metric_ids": []string{d.metric["units"]}}
	if status, _, _ := d.read(jobID, grant, other); status != http.StatusNotFound {
		t.Errorf("a grid outside the job's model: %d, want 404", status)
	}

	// The outcome is kept once.
	if status, out := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "succeeded", "result": map[string]any{"series": len(got.Series)}}); status != http.StatusOK {
		t.Fatalf("finish: %d %v", status, out)
	}
	if status, _ := d.worker("/v1/jobs/"+jobID+"/finish", testForecastingToken, grant, map[string]any{"status": "failed"}); status != http.StatusConflict {
		t.Errorf("a second outcome: %d, want 409", status)
	}
	job := d.call("GET", "/api/forecasting/jobs/"+jobID, d.dev, nil)
	if job["status"] != "succeeded" || job["result"] == nil {
		t.Errorf("job after finish: %v", job)
	}
	list := d.call("GET", "/api/forecasting/jobs?model_id="+d.modelID, d.dev, nil)
	if jobs, _ := list["jobs"].([]any); len(jobs) != 1 {
		t.Errorf("the model's jobs: %v", list)
	}
}

// A job reads as the person it runs for, under their access rules as they
// are at each read: a restricted user's job reads only their slice, and a
// right withdrawn during the run stops the next read.
// Requirements: ACT-02, DEP-02, SEC-01
func TestServicesGrantReadsOnlyTheSlice(t *testing.T) {
	d := setupServiceDemo(t)
	ctx := context.Background()
	d.setAccessRules(d.roID, member(d.geo["UK"], "read"), member(d.geo["DE"], "read"), member(d.geo["AMER"], "hidden"))
	// No business-user route starts a job yet (the Forecast widget, stage 3):
	// stored as that route will store it.
	if _, err := services.NewStore(d.pool).Create(ctx, services.NewJob{Service: services.Forecasting, Kind: "probe",
		ApplicationID: d.appID, ModelID: d.modelID, RequestedBy: d.roID, Subject: d.ro}); err != nil {
		t.Fatal(err)
	}
	jobID, grant := d.claim("w1")
	spec := map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"], d.metric["revenue"]}}
	status, got, raw := d.read(jobID, grant, spec)
	if status != http.StatusOK {
		t.Fatalf("read: %d %v", status, raw)
	}
	seen := map[string]bool{}
	for _, s := range got.Series {
		seen[s.Key[d.geoDim]] = true
	}
	if seen["US"] || seen["CA"] || !seen["UK"] || !seen["DE"] {
		t.Errorf("a restricted person's job read regions %v, want UK and DE only", seen)
	}
	if status, _, _ := d.read(jobID, grant, map[string]any{"grid_id": d.gridID, "metric_ids": []string{d.metric["units"]},
		"filters": map[string][]string{d.geoDim: {"US"}}}); status != http.StatusBadRequest {
		t.Errorf("a filter naming a hidden member: %d, want 400", status)
	}
	// The person loses EMEA during the run: the next read has nothing of it.
	d.setAccessRules(d.roID, member(d.geo["EMEA"], "hidden"), member(d.geo["AMER"], "hidden"))
	_, after, _ := d.read(jobID, grant, spec)
	for _, s := range after.Series {
		t.Errorf("after the rights were withdrawn the read still has %v", s.Key)
	}
}

// G2: the batch route and copy values share one all-or-nothing write. Many
// cells are stored in one statement per step, with the same outcome as one
// by one: values, a cleared cell archived, a duplicate refused, the route's
// limit kept.
func TestSharedCellWrite(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	ctx := context.Background()
	cell := func(metric, geo, prod, period string, v any) map[string]any {
		c := map[string]any{"metric_id": d.metric[metric], "dim_codes": map[string]string{d.geoDim: geo, d.prodDim: prod, d.periodDim: period}}
		if v == "clear" {
			c["clear"] = true
		} else {
			c["value"] = v
		}
		return c
	}
	var batch []map[string]any
	for _, q := range []string{"Q1", "Q2", "Q3", "Q4"} {
		batch = append(batch, cell("units", "DE", "LICENSE", q, 10), cell("revenue", "DE", "LICENSE", q, 1000))
	}
	batch = append(batch, cell("units", "UK", "LAPTOP", "Q1", "clear"), cell("units", "UK", "LAPTOP", "Q2", 0))
	res := d.call("POST", "/api/cells/batch", d.dev, map[string]any{"model_id": d.modelID, "revision_id": d.revID, "cells": batch})
	if res["cells"] != float64(10) || res["cleared"] != float64(1) {
		t.Fatalf("batch: %v", res)
	}
	var n int
	var sum float64
	if err := d.pool.QueryRow(ctx, `SELECT count(*), sum(value) FROM runtime.fact_input
		WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND dim_members->>$3 = 'DE' AND dim_members->>$4 = 'LICENSE'`,
		d.revID, d.metric["revenue"], d.geoDim, d.prodDim).Scan(&n, &sum); err != nil || n != 4 || sum != 4000 {
		t.Errorf("DE licence revenue: %d rows, sum %v (%v), want 4 rows of 1000", n, sum, err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.fact_input
		WHERE revision_id = $1::uuid AND metric_id = $2::uuid AND dim_members->>$3 = 'UK' AND dim_members->>$4 = 'LAPTOP' AND dim_members->>$5 = 'Q1'`,
		d.revID, d.metric["units"], d.geoDim, d.prodDim, d.periodDim).Scan(&n); err != nil || n != 0 {
		t.Errorf("the cleared cell still has %d rows (%v)", n, err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.fact_input_history
		WHERE metric_id = $1::uuid AND dim_members->>$2 = 'UK' AND dim_members->>$3 = 'Q1' AND delete_reason = 'cleared'`,
		d.metric["units"], d.geoDim, d.periodDim).Scan(&n); err != nil || n == 0 {
		t.Errorf("the cleared cell is not archived as cleared: %d (%v)", n, err)
	}
	d.awaitCalc("margin", map[string]string{d.geoDim: "DE", d.prodDim: "LICENSE", d.periodDim: "Q3"}, 1000)

	dup := []map[string]any{cell("units", "DE", "LICENSE", "Q1", 1), cell("units", "DE", "LICENSE", "Q1", 2)}
	if status, raw := d.req("POST", "/api/cells/batch", d.dev, map[string]any{"model_id": d.modelID, "cells": dup}); status != http.StatusUnprocessableEntity ||
		!strings.Contains(string(raw), "the same cell as cell 0") {
		t.Errorf("a duplicate cell: %d %s", status, raw)
	}
	big := make([]map[string]any, maxCellBatch+1)
	for i := range big {
		big[i] = cell("units", "DE", "LICENSE", "Q1", i)
	}
	if status, _ := d.req("POST", "/api/cells/batch", d.dev, map[string]any{"model_id": d.modelID, "cells": big}); status != http.StatusBadRequest {
		t.Errorf("%d cells through the batch route: %d, want its limit kept", len(big), status)
	}
}

// DEP-01: the core platform without either optional service (no tokens,
// nothing connected): grids are written and read, the services' status says
// neither is installed, and a forecast is refused with that said, never
// queued.
// Requirements: DEP-01
func TestCoreWithoutTheServices(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	if status, raw := d.writeCell(d.westRep, "revenue", "UK", "LAPTOP", "Q1", 777000); status != http.StatusOK {
		t.Fatalf("a cell written without the services: %d %s", status, raw)
	}
	st := d.call("GET", "/api/services/status", d.dev, nil)
	for _, s := range []string{"forecasting", "advisor"} {
		if m, _ := st[s].(map[string]any); m == nil || m["state"] != "not_installed" {
			t.Fatalf("%s without the services: %v", s, st[s])
		}
	}
	status, raw := d.req("POST", "/api/forecasting/jobs", d.dev, map[string]any{"model_id": d.modelID, "kind": "probe", "input": map[string]any{}})
	if status < 400 || !strings.Contains(string(raw), "not") {
		t.Fatalf("a forecast without the services: %d %s", status, raw)
	}
	var queued int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM service.job`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("jobs kept without the services: %d (%v)", queued, err)
	}
}
