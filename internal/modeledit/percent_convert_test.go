package modeledit

import "testing"

// convertFormula rewrites only what it can prove: a percentage built as
// "… * 100" loses it, "p / 100" and "x * p / 100" lose the "/ 100", and a
// percentage copied, added or subtracted needs nothing; anything else that
// reads a percentage, or a percentage it cannot place, is left for review.
func TestConvertFormulaForFractions(t *testing.T) {
	pct := map[string]bool{"growth": true, "margin_pct": true, "tax_rate": true}
	for _, c := range []struct {
		text   string
		isPct  bool
		after  string
		review bool
	}{
		{"={margin} / {revenue} * 100", true, "={margin} / {revenue}", false},
		{"(revenue - cost) / revenue * 100", true, "(revenue - cost) / revenue", false},
		{"100 * (gross / revenue)", true, "(gross / revenue)", false},
		{"100 * gross / revenue", true, "", true}, // (100 * gross) / revenue: the 100 is not the whole formula's
		{"revenue - cost * 100", true, "", true},  // the "* 100" is not the whole formula's
		{"margin / revenue", true, "", true},      // no "* 100": scale unknown
		{"margin_pct", true, "margin_pct", false}, // a copy scales with its source
		{"margin_pct - growth", true, "margin_pct - growth", false},
		{"revenue * growth / 100", false, "revenue * growth", false},
		{"growth / 100 * revenue", false, "growth * revenue", false},
		{"revenue * (1 + growth / 100)", false, "revenue * (1 + growth)", false},
		{"{revenue} * {tax_rate} / 100", false, "{revenue} * {tax_rate}", false},
		{"IF(growth > 20, 1, 0)", false, "", true},         // a threshold in percent units
		{"revenue * growth", false, "", true},              // already a product with a percentage: scale unknown
		{"revenue - cost", false, "revenue - cost", false}, // reads no percentage
	} {
		after, ok, reason := convertFormula(c.text, c.isPct, pct)
		if c.review {
			if ok {
				t.Errorf("%q: rewritten to %q, want it left for review", c.text, after)
			}
			continue
		}
		if !ok || after != c.after {
			t.Errorf("%q: %q ok=%v (%s), want %q", c.text, after, ok, reason, c.after)
		}
	}
}
