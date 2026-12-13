package formula

import "testing"

// LOOKUP where nothing is recorded is blank, as a cell nobody entered and
// as the *VALUE functions are: ISBLANK of it is TRUE, so a missing rate
// reaches its fallback, and arithmetic reads 0. It read 0 until 2026-12-12
// (owner decision); only a source with no value there by its own rules
// (time summary none over several periods) was blank. A recorded value,
// a recorded 0 included, is not blank.
func TestLookupOfNothingRecordedIsBlank(t *testing.T) {
	m := dimModel()
	cell := map[string]string{"region": "DE", "product": "A100", "currency": "EUR"}
	nothing := `LOOKUP(sales, region, "FR", product, "A200")` // Resolve: (0, found=false)

	ctx := m.ctx(cell)
	if v := evalIn(t, ctx, nothing); !v.IsBlank() {
		t.Errorf("%s = %v, want blank", nothing, v)
	}
	if v := evalIn(t, ctx, "IF(ISBLANK("+nothing+"), 1, 2)"); !isNum(v, 1) {
		t.Errorf("ISBLANK of it = %v, want TRUE (1)", v)
	}
	if v := evalIn(t, ctx, nothing+" + 5"); !isNum(v, 5) {
		t.Errorf("arithmetic on it = %v, want 5", v)
	}
	if v := evalIn(t, ctx, `LOOKUP(sales, region, "US")`); !isNum(v, 100) {
		t.Errorf("a recorded value = %v, want 100", v)
	}
}

func isNum(v Value, want float64) bool {
	n, ok := v.Number()
	return ok && !v.IsBlank() && n == want
}
