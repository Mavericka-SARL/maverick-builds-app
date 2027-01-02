package services_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
)

// The shared test database's container goes when this package's tests are
// done (testdb.Run).
func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }

// ── grants ──────────────────────────────────────────────────────────────────

// Requirements: DEP-02
func TestGrantSignVerify(t *testing.T) {
	s := services.NewSigner("a secret every gateway holds")
	now := time.Now()
	g := services.Grant{CustomerID: "c1", JobID: "j1", Service: "forecasting", AppID: "a1", ModelID: "m1",
		UserID: "u1", Actions: []string{"read"}, WorkerID: "w1"}
	tok, err := s.Sign(g, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(tok, now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.JobID != "j1" || got.CustomerID != "c1" || !got.Allows("read") || got.Allows("write") {
		t.Errorf("grant read back as %+v", got)
	}
	if _, err := s.Verify(tok, now.Add(2*time.Minute)); !errors.Is(err, services.ErrGrantExpired) {
		t.Errorf("an expired grant: %v, want ErrGrantExpired", err)
	}
	// Any change to the payload breaks the signature: a worker cannot widen
	// its own grant (another job, another person, write).
	payload, sig, _ := strings.Cut(tok, ".")
	forged := strings.Replace(payload, "j", "k", 1) + "." + sig
	if _, err := s.Verify(forged, now); !errors.Is(err, services.ErrGrantInvalid) {
		t.Errorf("a changed grant: %v, want ErrGrantInvalid", err)
	}
	if _, err := services.NewSigner("another installation's secret").Verify(tok, now); !errors.Is(err, services.ErrGrantInvalid) {
		t.Errorf("a grant signed by another installation: %v, want ErrGrantInvalid", err)
	}
	if services.NewSigner("") != nil {
		t.Error("no secret must give no signer")
	}
}

// ── series ──────────────────────────────────────────────────────────────────

func ip(i int) *int { return &i }

// A grid of region × product × month, with a total region and a calculated
// member, as the grid's description gives it to the person reading.
func sampleDesc() services.GridDesc {
	return services.GridDesc{RevisionID: "r1", Dimensions: []services.DescDim{
		{ID: "geo", Name: "region", DimensionType: "standard", Members: []services.DescMember{
			{Code: "EMEA"}, {Code: "UK", ParentCode: "EMEA"}, {Code: "DE", ParentCode: "EMEA"}, {Code: "US"},
		}},
		{ID: "prod", Name: "product", DimensionType: "standard", Members: []services.DescMember{
			{Code: "A"}, {Code: "B"}, {Code: "VAR", Formula: "{A}-{B}"},
		}},
		{ID: "t", Name: "month", DimensionType: "time", Members: []services.DescMember{
			{Code: "FY"}, {Code: "M2", ParentCode: "FY", TimeIndex: ip(2)}, {Code: "M1", ParentCode: "FY", TimeIndex: ip(1)},
			{Code: "M3", ParentCode: "FY", TimeIndex: ip(3)},
		}},
	}, Metrics: []services.DescMetric{
		{ID: "units", Name: "units", IsInput: true, DimensionIDs: []string{"geo", "prod", "t"}},
		{ID: "margin", Name: "margin", DimensionIDs: []string{"geo", "prod", "t"}},
		{ID: "note", Name: "note", Format: "text", IsInput: true, DimensionIDs: []string{"geo", "t"}},
		{ID: "rate", Name: "rate", IsInput: true, DimensionIDs: []string{"geo"}},
	}}
}

// Requirements: FCT-02
func TestSeriesShape(t *testing.T) {
	desc := sampleDesc()
	plan, err := services.Plan(services.SeriesSpec{GridID: "g", MetricIDs: []string{"units", "margin"},
		Filters: map[string][]string{"geo": {"EMEA"}}}, desc)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Leaves["geo"]; strings.Join(got, ",") != "DE,UK" {
		t.Fatalf("EMEA stands for %v, want its leaves DE and UK", got)
	}
	cells := services.GridCells{Cells: map[string]float64{
		"units:UK:A:M1": 10, "units:UK:A:M3": 30, "units:DE:B:M2": 5,
		"units:US:A:M1":  99, // outside the filter
		"margin:UK:A:M1": 1.5,
	}, Withheld: []string{"margin:UK:A:M2"}, RecalcPending: true}
	got, err := services.Shape(plan, desc, cells)
	if err != nil {
		t.Fatal(err)
	}
	if codes := []string{got.Time.Periods[0].Code, got.Time.Periods[1].Code, got.Time.Periods[2].Code}; strings.Join(codes, ",") != "M1,M2,M3" || len(got.Time.Periods) != 3 {
		t.Fatalf("periods %v, want the leaves M1, M2, M3 in time order", got.Time.Periods)
	}
	want := map[string]struct {
		values []any
		states []string
	}{
		"units UK A": {[]any{10.0, nil, 30.0}, []string{"ok", "missing", "ok"}},
		"units DE B": {[]any{nil, 5.0, nil}, []string{"missing", "ok", "missing"}},
		// A calculated metric while a recalculation reaching it is pending:
		// the value before it, marked.
		"margin UK A": {[]any{1.5, nil, nil}, []string{"not_calculated", "hidden", "missing"}},
	}
	if len(got.Series) != len(want) {
		t.Fatalf("%d series, want %d: %+v", len(got.Series), len(want), got.Series)
	}
	for _, s := range got.Series {
		name := s.Metric + " " + s.Key["geo"] + " " + s.Key["prod"]
		w, ok := want[name]
		if !ok {
			t.Errorf("unexpected series %s", name)
			continue
		}
		for i, v := range s.Values {
			var have any
			if v != nil {
				have = *v
			}
			if have != w.values[i] {
				t.Errorf("%s period %d = %v, want %v", name, i, have, w.values[i])
			}
		}
		states := s.States
		if states == nil {
			states = []string{"ok", "ok", "ok"}
		}
		if strings.Join(states, ",") != strings.Join(w.states, ",") {
			t.Errorf("%s states %v, want %v", name, states, w.states)
		}
	}
	if got.Counts.OK != 3 || got.Counts.Missing != 4 || got.Counts.Hidden != 1 || got.Counts.NotCalculated != 1 {
		t.Errorf("counts %+v", got.Counts)
	}
	// The key dimensions carry the hierarchy for totals, without calculated
	// members.
	for _, d := range got.Dimensions {
		for _, m := range d.Members {
			if m.Code == "VAR" {
				t.Error("a calculated member is listed among the key dimension's members")
			}
			if m.Code == "EMEA" && m.Leaf {
				t.Error("EMEA is a parent, not a leaf")
			}
		}
	}
}

// EmptyFor answers every leaf cell of a metric in the slice, blank ones
// included (an optimisation's decisions), and a filter on the time dimension
// narrows the periods themselves.
func TestSeriesEmptyFor(t *testing.T) {
	desc := sampleDesc()
	plan, err := services.Plan(services.SeriesSpec{GridID: "g", MetricIDs: []string{"units", "margin"}, EmptyFor: []string{"units"},
		Filters: map[string][]string{"geo": {"EMEA"}, "t": {"M2", "M3"}}}, desc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := services.Shape(plan, desc, services.GridCells{Cells: map[string]float64{"units:UK:A:M3": 30, "margin:DE:B:M2": 2, "units:UK:A:M1": 10}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Time.Periods) != 2 || got.Time.Periods[0].Code != "M2" || got.Time.Periods[1].Code != "M3" {
		t.Fatalf("periods %v, want M2 and M3", got.Time.Periods)
	}
	units := map[string][]*float64{}
	margins := 0
	for _, s := range got.Series {
		switch s.Metric {
		case "units":
			units[s.Key["geo"]+"/"+s.Key["prod"]] = s.Values
		case "margin":
			margins++
		}
	}
	// DE and UK × A and B (VAR is calculated): four, three of them blank.
	if len(units) != 4 || units["UK/A"][1] == nil || *units["UK/A"][1] != 30 || units["UK/A"][0] != nil || units["DE/B"] == nil || units["DE/B"][0] != nil {
		t.Errorf("units' series: %v", units)
	}
	if margins != 1 {
		t.Errorf("margin, not in empty_for, has %d series, want only the one with a value", margins)
	}
	if _, err := services.Plan(services.SeriesSpec{GridID: "g", MetricIDs: []string{"units"}, EmptyFor: []string{"margin"}}, desc); err == nil {
		t.Error("empty_for naming a metric the read does not ask for was taken")
	}
}

// Requirements: FCT-02
func TestSeriesPlanRefusals(t *testing.T) {
	desc := sampleDesc()
	for name, spec := range map[string]services.SeriesSpec{
		"no metric":         {GridID: "g"},
		"unknown metric":    {GridID: "g", MetricIDs: []string{"nope"}},
		"text metric":       {GridID: "g", MetricIDs: []string{"note"}},
		"not along time":    {GridID: "g", MetricIDs: []string{"rate"}},
		"hidden member":     {GridID: "g", MetricIDs: []string{"units"}, Filters: map[string][]string{"geo": {"FR"}}},
		"calculated member": {GridID: "g", MetricIDs: []string{"units"}, Filters: map[string][]string{"prod": {"VAR"}}},
		"foreign dimension": {GridID: "g", MetricIDs: []string{"units"}, Filters: map[string][]string{"other": {"X"}}},
		"not a time dim":    {GridID: "g", MetricIDs: []string{"units"}, TimeDimensionID: "nope"},
	} {
		if _, err := services.Plan(spec, desc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ── the job store ───────────────────────────────────────────────────────────

type fixture struct {
	pool                   *pgxpool.Pool
	store                  *services.Store
	appID, modelID, userID string
}

func setup(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	pool := testdb.New(t, migrationfs.FS, ".")
	f := fixture{pool: pool, store: services.NewStore(pool)}
	q := func(sql string, args ...any) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	cust := q(`INSERT INTO core.customer (name, plan) VALUES ('Co', 'enterprise') RETURNING id::text`)
	ws := q(`INSERT INTO core.workspace (customer_id, name) VALUES ($1::uuid, 'W') RETURNING id::text`, cust)
	f.appID = q(`INSERT INTO core.application (workspace_id, customer_id, name, mode) VALUES ($1::uuid, $2::uuid, 'A', 'planning') RETURNING id::text`, ws, cust)
	f.modelID = q(`INSERT INTO core.model (application_id, name) VALUES ($1::uuid, 'M') RETURNING id::text`, f.appID)
	f.userID = q(`INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id) VALUES ('s1', 'a@b.c', 'A', $1::uuid) RETURNING id::text`, cust)
	return f
}

func (f fixture) job(t *testing.T) *services.Job {
	t.Helper()
	j, err := f.store.Create(context.Background(), services.NewJob{Service: services.Forecasting, Kind: "probe",
		ApplicationID: f.appID, ModelID: f.modelID, RequestedBy: f.userID, Subject: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// Requirements: DEP-03, OPS-01
func TestJobClaimedOnce(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for range 20 {
		f.job(t)
	}
	// Eight workers claim at once: every job is given to exactly one.
	var mu sync.Mutex
	got := map[string]string{}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker := "w" + string(rune('a'+w))
			for {
				j, err := f.store.Claim(ctx, services.Forecasting, worker, time.Minute, nil)
				if err != nil {
					t.Error(err)
					return
				}
				if j == nil {
					return
				}
				mu.Lock()
				if prev, dup := got[j.ID]; dup {
					t.Errorf("job %s given to %s and %s", j.ID, prev, worker)
				}
				got[j.ID] = worker
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(got) != 20 {
		t.Errorf("%d jobs claimed, want 20", len(got))
	}
	if j, _ := f.store.Claim(ctx, services.Advisor, "w", time.Minute, nil); j != nil {
		t.Error("an advisor worker was given a forecasting job")
	}
}

// A worker that stops loses its job when its lease runs out; another takes
// it, and only the holder's result is kept.
// Requirements: DEP-03, OPS-01
func TestJobLeaseLostOneResult(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	j := f.job(t)
	a, err := f.store.Claim(ctx, services.Forecasting, "worker-a", time.Minute, nil)
	if err != nil || a == nil || a.ID != j.ID {
		t.Fatalf("claim: %v %v", a, err)
	}
	if again, _ := f.store.Claim(ctx, services.Forecasting, "worker-b", time.Minute, nil); again != nil {
		t.Fatal("a held job was given out again before its lease ran out")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE service.job SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, j.ID); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.Claim(ctx, services.Forecasting, "worker-b", time.Minute, nil)
	if err != nil || b == nil || b.AttemptCount != 2 {
		t.Fatalf("after the lease ran out: %+v %v, want the job on its second attempt", b, err)
	}
	if _, err := f.store.Renew(ctx, j.ID, "worker-a", time.Minute, nil); !errors.Is(err, services.ErrNotHeld) {
		t.Errorf("the worker that lost it renewed: %v", err)
	}
	if _, err := f.store.Finish(ctx, j.ID, "worker-a", services.Outcome{Status: services.StatusSucceeded, Result: json.RawMessage(`{"from":"a"}`)}); !errors.Is(err, services.ErrNotHeld) {
		t.Errorf("the worker that lost it finished it: %v", err)
	}
	done, err := f.store.Finish(ctx, j.ID, "worker-b", services.Outcome{Status: services.StatusSucceeded, Result: json.RawMessage(`{"from":"b"}`)})
	if err != nil || done.Status != services.StatusSucceeded {
		t.Fatalf("holder's finish: %v %v", done, err)
	}
	// The same answer again (lost on its way back) changes nothing.
	if again, err := f.store.Finish(ctx, j.ID, "worker-b", services.Outcome{Status: services.StatusSucceeded, Result: json.RawMessage(`{"from":"b2"}`)}); err != nil || string(again.Result) != `{"from": "b"}` {
		t.Errorf("finish again: %s %v, want the first result kept", again.Result, err)
	}
	if _, err := f.store.Finish(ctx, j.ID, "worker-a", services.Outcome{Status: services.StatusFailed}); !errors.Is(err, services.ErrNotHeld) {
		t.Errorf("another worker's outcome after the end: %v", err)
	}
}

// Requirements: DEP-03, OPS-01
func TestJobWorkerLostTooOften(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	j := f.job(t)
	for i := range 3 {
		got, err := f.store.Claim(ctx, services.Forecasting, "w", time.Minute, nil)
		if err != nil || got == nil {
			t.Fatalf("attempt %d: %v %v", i+1, got, err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE service.job SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := f.store.Claim(ctx, services.Forecasting, "w", time.Minute, nil); err != nil || got != nil {
		t.Fatalf("a fourth attempt was given: %v %v", got, err)
	}
	end, _ := f.store.Get(ctx, j.ID)
	if end.Status != services.StatusFailed || end.ErrorCode != services.ErrCodeWorkerLost {
		t.Errorf("after three lost workers: %s %s, want failed worker_lost", end.Status, end.ErrorCode)
	}
}

// Requirements: DEP-03, FCT-01, OPS-01
func TestJobCancel(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	waiting := f.job(t)
	if got, err := f.store.Cancel(ctx, waiting.ID); err != nil || got.Status != services.StatusCancelled {
		t.Fatalf("a waiting job: %v %v, want cancelled at once", got, err)
	}
	running := f.job(t)
	if _, err := f.store.Claim(ctx, services.Forecasting, "w", time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.Cancel(ctx, running.ID); got.Status != services.StatusRunning || !got.CancelRequested {
		t.Fatalf("a running job: %s cancel=%v, want running and asked to stop", got.Status, got.CancelRequested)
	}
	if stop, err := f.store.Renew(ctx, running.ID, "w", time.Minute, json.RawMessage(`{"stage":"fit"}`)); err != nil || !stop {
		t.Errorf("renew: stop=%v %v, want told to stop", stop, err)
	}
	// Its worker gone, the next claim cancels it instead of giving it out.
	if _, err := f.pool.Exec(ctx, `UPDATE service.job SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, running.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.Claim(ctx, services.Forecasting, "w2", time.Minute, nil); got != nil {
		t.Errorf("a cancelled job was given out: %v", got.ID)
	}
	if got, _ := f.store.Get(ctx, running.ID); got.Status != services.StatusCancelled {
		t.Errorf("status %s, want cancelled", got.Status)
	}
}

// Requirements: DEP-03
func TestPresence(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	p := services.NewPresence(f.pool)
	if _, running, _ := p.Workers(ctx, services.Forecasting); running != 0 {
		t.Fatal("a worker before any was seen")
	}
	if err := p.Seen(ctx, services.Forecasting, "host-1", "0.1", nil); err != nil {
		t.Fatal(err)
	}
	if ws, running, _ := p.Workers(ctx, services.Forecasting); running != 1 || ws[0].ID != "host-1" {
		t.Fatalf("after one asked for work: %v %d", ws, running)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE platform.service_worker SET last_seen_at = now() - interval '2 minutes'`); err != nil {
		t.Fatal(err)
	}
	if _, running, _ := p.Workers(ctx, services.Forecasting); running != 0 {
		t.Error("a worker unseen for two minutes still counts as running")
	}

	// A hint stays when a job was stored after the look that found none.
	// Hints name tenants of the control database's directory (a database
	// per tenant).
	var cust string
	if err := f.pool.QueryRow(ctx, `INSERT INTO platform.tenant_database (customer_id, name, database, status)
		VALUES (gen_random_uuid(), 'T', 'tenant_t', 'ready') RETURNING customer_id::text`).Scan(&cust); err != nil {
		t.Fatal(err)
	}
	if err := p.Hint(ctx, cust, services.Forecasting); err != nil {
		t.Fatal(err)
	}
	hinted, at, err := p.Hinted(ctx, services.Forecasting)
	if err != nil || len(hinted) != 1 {
		t.Fatalf("hinted %v %v", hinted, err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := p.Hint(ctx, cust, services.Forecasting); err != nil { // a job stored meanwhile
		t.Fatal(err)
	}
	if err := p.Unhint(ctx, cust, services.Forecasting, at); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := p.Hinted(ctx, services.Forecasting); len(again) != 1 {
		t.Error("a hint written after the look was removed")
	}
	_, at, _ = p.Hinted(ctx, services.Forecasting)
	if err := p.Unhint(ctx, cust, services.Forecasting, at); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := p.Hinted(ctx, services.Forecasting); len(again) != 0 {
		t.Error("the hint stayed after a look found nothing")
	}
}

// In one shared database tenants take turns: a second tenant's job, queued
// after the first tenant's three, is handed out second, not last; then the
// first tenant's go on. A tenant served longest ago (or never) comes first.
// Requirements: OPS-01
func TestClaimTakesTurnsAcrossTenants(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	q := func(sql string, args ...any) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	cust2 := q(`INSERT INTO core.customer (name, plan) VALUES ('Other', 'enterprise') RETURNING id::text`)
	ws2 := q(`INSERT INTO core.workspace (customer_id, name) VALUES ($1::uuid, 'W2') RETURNING id::text`, cust2)
	app2 := q(`INSERT INTO core.application (workspace_id, customer_id, name, mode) VALUES ($1::uuid, $2::uuid, 'B', 'planning') RETURNING id::text`, ws2, cust2)
	model2 := q(`INSERT INTO core.model (application_id, name) VALUES ($1::uuid, 'M2') RETURNING id::text`, app2)
	user2 := q(`INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id) VALUES ('s2', 'b@b.c', 'B', $1::uuid) RETURNING id::text`, cust2)
	var first []string
	for range 3 {
		first = append(first, f.job(t).ID)
	}
	other, err := f.store.Create(ctx, services.NewJob{Service: services.Forecasting, Kind: "probe",
		ApplicationID: app2, ModelID: model2, RequestedBy: user2, Subject: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for {
		j, err := f.store.Claim(ctx, services.Forecasting, "w", time.Minute, nil)
		if err != nil {
			t.Fatal(err)
		}
		if j == nil {
			break
		}
		order = append(order, j.ID)
	}
	want := []string{first[0], other.ID, first[1], first[2]}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("claimed %v, want %v (the other tenant's job second)", order, want)
	}
}

// DEP-04: a CPU worker leaves an accelerated algorithm to a running GPU
// worker that offers it, and keeps everything else; with no GPU worker
// running (or one not offering it), it keeps it too.
// Requirements: DEP-04
func TestCPUWorkerLeavesAcceleratedJobsToAGPUWorker(t *testing.T) {
	cpuCat := json.RawMessage(`{"device":"cpu","methods":[{"id":"auto_ets"},{"id":"chronos_bolt_small","accelerated":true}]}`)
	gpuCat := json.RawMessage(`{"device":"gpu","methods":[{"id":"chronos_bolt_small","accelerated":true},{"id":"seasonal_naive"}]}`)
	offers := services.Offers(cpuCat)
	if got := services.LeaveToGPUWorkers(offers, []services.RunningCatalogue{{Catalogue: cpuCat}}); strings.Join(got, ",") != "auto_ets,chronos_bolt_small" {
		t.Fatalf("no GPU worker: %v", got)
	}
	if got := services.LeaveToGPUWorkers(offers, []services.RunningCatalogue{{Catalogue: cpuCat}, {Catalogue: gpuCat}}); strings.Join(got, ",") != "auto_ets" {
		t.Fatalf("with a GPU worker: %v", got)
	}
	if services.DeviceOf(json.RawMessage(`{"methods":[]}`)) != "cpu" || services.DeviceOf(gpuCat) != services.DeviceGPU {
		t.Fatal("device")
	}
}
