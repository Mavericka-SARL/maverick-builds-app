package gateway

import (
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/importpkg"
)

// A file's value written as a percentage ("25%", as a workbook shows a
// percent cell) imports as the target holds it: 25 in a percentage of a
// model holding percent units (O059: it was refused or read as 0.25, which
// showed 0.25%), 0.25 in a model holding fractions and in a plain number
// metric — as Excel holds it (owner decision 2026-12-13). A plain number is
// taken as written.
func TestImportReadsPercentTextByTheModel(t *testing.T) {
	f := setupDimFormulaFixture(t)
	ctx := t.Context()
	f.call("POST", "/api/developer/metrics", map[string]any{"name": "growth", "is_input": true, "format": "percentage", "revision_id": f.revID})
	f.call("POST", "/api/developer/metrics", map[string]any{"name": "units_sold", "is_input": true, "format": "number", "revision_id": f.revID})
	resolve := func(growth, units string) (float64, float64) {
		t.Helper()
		staged, errs, err := importpkg.ResolveRows(ctx, f.pool, f.modelID, f.revID, []string{"growth", "units_sold"},
			[]importpkg.RawRow{{RowNumber: 2, Cells: map[string]string{"growth": growth, "units_sold": units}}})
		if err != nil || len(errs) > 0 || len(staged) != 2 {
			t.Fatalf("resolve %q, %q: %v %v %d rows", growth, units, err, errs, len(staged))
		}
		var g, u float64
		for _, r := range staged {
			var name string
			if err := f.pool.QueryRow(ctx, `SELECT name FROM model.metric_def WHERE id=$1::uuid`, r.MetricID).Scan(&name); err != nil {
				t.Fatal(err)
			}
			if name == "growth" {
				g = r.Value
			} else {
				u = r.Value
			}
		}
		return g, u
	}
	// The fixture's model was made before the setting: percent units.
	if g, u := resolve("25%", "12.5%"); g != 25 || u != 0.125 {
		t.Errorf("percent units: growth %v, units_sold %v; want 25 and 0.125", g, u)
	}
	if g, _ := resolve("(3 %)", "7"); g != -3 {
		t.Errorf("percent units: (3 %%) read %v, want -3", g)
	}
	if g, u := resolve("25", "7"); g != 25 || u != 7 {
		t.Errorf("plain numbers: %v, %v; want 25 and 7 as written", g, u)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE core.model SET percent_mode='fractions' WHERE id=$1::uuid`, f.modelID); err != nil {
		t.Fatal(err)
	}
	if g, u := resolve("25%", "12.5%"); g != 0.25 || u != 0.125 {
		t.Errorf("fractions: growth %v, units_sold %v; want 0.25 and 0.125", g, u)
	}
	if g, _ := resolve("0.25", "7"); g != 0.25 {
		t.Errorf("fractions: a plain 0.25 read %v, want 0.25 as written", g)
	}
}

// The AI Developer's percent_fractions (a sheet holding 0.23 for 23%)
// multiplies a percentage by 100 in a model holding percent units only: a
// model holding fractions stores 0.23 as the sheet does.
func TestAIPercentFractionsFollowTheModel(t *testing.T) {
	f := setupDimFormulaFixture(t)
	ctx := t.Context()
	growth := f.call("POST", "/api/developer/metrics", map[string]any{"name": "growth", "is_input": true, "format": "percentage", "revision_id": f.revID})
	units := f.call("POST", "/api/developer/metrics", map[string]any{"name": "units_sold", "is_input": true, "format": "number", "revision_id": f.revID})
	scale := func() (float64, float64) {
		staged := []importpkg.StagingRow{{MetricID: growth, Value: 0.23}, {MetricID: units, Value: 7}}
		(&handler{}).scalePercentFractions(ctx, f.pool, staged)
		return staged[0].Value, staged[1].Value
	}
	if g, u := scale(); g != 23 || u != 7 {
		t.Errorf("percent units: %v, %v; want 23 and 7", g, u)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE core.model SET percent_mode='fractions' WHERE id=$1::uuid`, f.modelID); err != nil {
		t.Fatal(err)
	}
	if g, u := scale(); g != 0.23 || u != 7 {
		t.Errorf("fractions: %v, %v; want 0.23 and 7", g, u)
	}
}

// The AI's import warns of likely mistaken units by the model: values of at
// most 1 for a percentage of a percent-units model (likely fractions),
// values over 1 for one of a fractions model (likely percent units).
func TestAIPercentWarningFollowsTheModel(t *testing.T) {
	f := setupDimFormulaFixture(t)
	ctx := t.Context()
	growth := f.call("POST", "/api/developer/metrics", map[string]any{"name": "growth", "is_input": true, "format": "percentage", "revision_id": f.revID})
	warn := func(v float64) string {
		return (&handler{}).percentFractionWarning(ctx, f.pool, []importpkg.StagingRow{{MetricID: growth, Value: v}})
	}
	if w := warn(0.25); !strings.Contains(w, "is a fraction") {
		t.Errorf("percent units, 0.25: %q, want the fraction warning", w)
	}
	if w := warn(25); w != "" {
		t.Errorf("percent units, 25: %q, want none", w)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE core.model SET percent_mode='fractions' WHERE id=$1::uuid`, f.modelID); err != nil {
		t.Fatal(err)
	}
	if w := warn(25); !strings.Contains(w, "holds percentages as fractions") || !strings.Contains(w, "0.01") {
		t.Errorf("fractions, 25: %q, want the over-1 warning", w)
	}
	if w := warn(0.25); w != "" {
		t.Errorf("fractions, 0.25: %q, want none", w)
	}
}
