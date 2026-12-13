package aiassistant

import (
	"strings"
	"testing"
)

// The turn's context says a model holds percentages as fractions, reversing
// the instructions' percent units for it (migration 208); a model holding
// percent units gets no such line, so its turns read exactly as before.
func TestApplicationContextSaysAModelHoldsFractions(t *testing.T) {
	mc := ModelContext{AppName: "App", ModelName: "Plan", ActiveRev: "Live", WorkingRev: "Draft"}
	if got := ApplicationContext(mc); strings.Contains(got, "Percentages") {
		t.Errorf("a percent-units model's context mentions percentages:\n%s", got)
	}
	mc.PercentFractions = true
	got := ApplicationContext(mc)
	if !strings.Contains(got, "FRACTIONS (0.25 = 25%)") || !strings.Contains(got, "no / 100") {
		t.Errorf("a fractions model's context does not say so:\n%s", got)
	}
}
