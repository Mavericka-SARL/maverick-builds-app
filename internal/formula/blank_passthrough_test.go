package formula

import (
	"testing"
	"time"
)

// A blank the formula returns stays blank: the branch IF, IFS, SWITCH,
// CHOOSE, IFERROR or IFNA chooses, and a bare reference (owner decision
// 2026-12-12). In the CRU build IF(ISBLANK(ob_end), o_end, ob_end) with
// both dates empty stored 0, a date of 30 Dec 1899, so ISBLANK downstream
// was FALSE and an output with no dates read overdue (2026-12-01).
// Arithmetic still reads 0, and so does an expression inside the formula
// (EvalNode: what a time function evaluates at another period).
func TestBlankPassesThroughTheValueAFormulaReturns(t *testing.T) {
	ctx := func() *EvalContext {
		return &EvalContext{
			Vars:  map[string]Value{"O_END": NumberVal(0), "OB_END": NumberVal(0), "X": NumberVal(5)},
			Blank: map[string]bool{"O_END": true, "OB_END": true},
		}
	}
	for _, c := range []catCase{
		{`IF(ISBLANK(ob_end), o_end, ob_end)`, blankV()},
		{`o_end`, blankV()},
		{`IF(ISBLANK(ob_end), x, ob_end)`, num(5)},
		{`IF(FALSE, x, o_end)`, blankV()},
		{`IFS(FALSE, x, TRUE, o_end)`, blankV()},
		{`SWITCH(2, 1, x, 2, o_end)`, blankV()},
		{`SWITCH(3, 1, x, o_end)`, blankV()},
		{`CHOOSE(2, x, o_end)`, blankV()},
		{`IFERROR(o_end, 1)`, blankV()},
		{`IFNA(o_end, 1)`, blankV()},
		{`IFERROR(1/0, o_end)`, blankV()},
		{`ISBLANK(IF(TRUE, o_end))`, boolean(true)},
		{`IF(TRUE, o_end) + 1`, num(1)},
		{`o_end + 0`, num(0)},
		{`IF(TRUE, o_end, 1) = 0`, boolean(true)}, // blank equals 0, as in Excel
	} {
		node, err := Parse(c.formula)
		if err != nil {
			t.Fatalf("%s: %v", c.formula, err)
		}
		c.want.check(t, c.formula, EvalResult(ctx(), node))
		v, err := EvalWithContext(c.formula, ctx())
		if err != nil {
			t.Fatalf("%s: %v", c.formula, err)
		}
		c.want.check(t, c.formula+" (EvalWithContext)", v)
	}
	// Inside the formula a blank still reads 0.
	if v := EvalNode(ctx(), mustParse(t, `o_end`)); !isNum(v, 0) {
		t.Errorf("o_end as an expression inside a formula = %v (%s), want 0", v, describe(v))
	}
}

// PREVIOUS of a pick-list before the first period reads nothing chosen,
// never the member "0" its dimension lacks: IF(ISBLANK(u), PREVIOUS(q), u)
// failed every cell of the CRU recurrence with #N/A (2026-12-01). Any other
// metric still reads 0 there.
func TestPreviousOfAPicklistBeforeTheFirstPeriodIsBlank(t *testing.T) {
	m := activityModel()
	ctx := picklistCtx(m, map[string]string{"activity": "A2"}, map[string]string{"ACT_STATUS": "STATUS"})
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx.Time = &TimeEvalContext{
		DimensionID: "month", Granularity: "month", FiscalYearStartMonth: 1, Position: 0,
		Periods: []TimePeriod{
			{Code: "2026-01", Index: 0, Start: jan, End: jan.AddDate(0, 1, -1)},
			{Code: "2026-02", Index: 1, Start: jan.AddDate(0, 1, 0), End: jan.AddDate(0, 2, -1)},
		},
		EvalAt: func(Node, int) Value {
			t.Fatal("no period before the first is evaluated")
			return BlankVal()
		},
	}
	for _, c := range []catCase{
		{`PREVIOUS(act_status)`, blankV()},
		{`ISBLANK(PREVIOUS(act_status))`, boolean(true)},
		{`IF(ISBLANK(PREVIOUS(act_status)), "Draft", PREVIOUS(act_status))`, text("Draft")},
		{`PREVIOUS(spend)`, num(0)},
	} {
		node, err := Parse(c.formula)
		if err != nil {
			t.Fatalf("%s: %v", c.formula, err)
		}
		c.want.check(t, c.formula, EvalNode(ctx, node))
	}
	codec, _ := ctx.Dim.Picklist("act_status")
	if v := PicklistResult(codec, "act_status", EvalNode(ctx, mustParse(t, `IF(FALSE, act_status, PREVIOUS(act_status))`))); !v.IsBlank() {
		t.Errorf("a pick-list result of PREVIOUS before the first period = %v (%s), want blank", v, describe(v))
	}
}

func mustParse(t *testing.T, text string) Node {
	t.Helper()
	n, err := Parse(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return n
}
