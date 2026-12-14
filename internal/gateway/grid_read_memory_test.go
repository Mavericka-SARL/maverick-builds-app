package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"sync/atomic"
	"testing"
	"time"
)

// TestGridReadMemory measures one full read of a grid of 108,900 calculated
// cells — a metric over two dimensions of 330 members, the size O139 was
// measured at (~55 MB held, 2026-10-15): the bytes the read allocates and the
// heap's peak above where it started. A measurement, not a check: it runs
// with MVX_MEASURE=1 and reports, failing only when the read does.
func TestGridReadMemory(t *testing.T) {
	if os.Getenv("MVX_MEASURE") == "" {
		t.Skip("a measurement: run with MVX_MEASURE=1")
	}
	f := setupRoundTripFixture(t)
	ctx := context.Background()
	dev := "rollup-test-approver"
	must := func(method, path string, body any) string {
		t.Helper()
		status, raw := doAs(t, f.rollupFixture, method, path, dev, f.appID, body)
		if status != http.StatusOK && status != http.StatusCreated {
			t.Fatalf("%s %s: %d %s", method, path, status, raw)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(raw), &out)
		return out.ID
	}
	const n = 330
	a := must("POST", "/api/developer/dimensions", map[string]any{"name": "big_a", "revision_id": f.workingRevID})
	b := must("POST", "/api/developer/dimensions", map[string]any{"name": "big_b", "revision_id": f.workingRevID})
	for _, d := range []string{a, b} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO model.dimension_member (dimension_id, code, label, sort_order)
			SELECT $1::uuid, 'M' || lpad(i::text, 4, '0'), 'Member ' || i, i FROM generate_series(1, $2::int) i`, d, n); err != nil {
			t.Fatal(err)
		}
	}
	in := must("POST", "/api/developer/metrics", map[string]any{"name": "big_in", "is_input": true, "format": "number", "revision_id": f.workingRevID})
	calc := must("POST", "/api/developer/metrics", map[string]any{"name": "big_calc", "is_input": false, "formula": "big_in * 2", "format": "number", "revision_id": f.workingRevID})
	grid := must("POST", "/api/developer/grids", map[string]any{"name": "Big", "revision_id": f.workingRevID})
	for _, p := range []string{"/metrics/" + in, "/metrics/" + calc, "/dimensions/" + a, "/dimensions/" + b} {
		must("POST", "/api/developer/grids/"+grid+p, nil)
	}
	time.Sleep(2 * time.Second) // the definitions' own recalculation
	if _, err := f.pool.Exec(ctx, `DELETE FROM runtime.calc_result WHERE metric_id = $1::uuid`, calc); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO runtime.calc_result (model_id, revision_id, metric_id, dim_members, value, calc_at)
		SELECT $1::uuid, $2::uuid, $3::uuid,
		       jsonb_build_object($4::text, 'M' || lpad(i::text, 4, '0'), $5::text, 'M' || lpad(j::text, 4, '0')), i * j, now()
		FROM generate_series(1, $6::int) i, generate_series(1, $6::int) j`,
		f.modelID, f.workingRevID, calc, a, b, n); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		status, raw := doAs(t, f.rollupFixture, "GET", "/api/grid?revision_id="+f.workingRevID+"&grid_def_id="+grid, dev, f.appID, nil)
		if status != http.StatusOK {
			t.Fatalf("grid read: %d %s", status, raw[:min(len(raw), 300)])
		}
		return raw
	}
	read()                                   // warm: plans, caches
	prof := os.Getenv("MVX_MEASURE_PROFILE") // a directory: allocs before and after the read
	if prof != "" {
		runtime.MemProfileRate = 4096
		read()
		writeAllocs(t, prof+"/before.pprof")
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				runtime.ReadMemStats(&m)
				if m.HeapAlloc > peak.Load() {
					peak.Store(m.HeapAlloc)
				}
			}
		}
	}()
	started := time.Now()
	raw := read()
	took := time.Since(started)
	close(stop)
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if prof != "" {
		writeAllocs(t, prof+"/after.pprof")
	}
	var g struct {
		Cells map[string]float64 `json:"cells"`
	}
	_ = json.Unmarshal([]byte(raw), &g)
	cells, size := len(g.Cells), len(raw)
	t.Logf("grid read of %d cells (%d KB answer) in %v: allocated %.1f MB, heap peak +%.1f MB",
		cells, size/1024, took.Round(time.Millisecond),
		float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(peak.Load()-before.HeapAlloc)/(1<<20))
}

func writeAllocs(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := pprof.Lookup("allocs").WriteTo(f, 0); err != nil {
		t.Fatal(err)
	}
}
