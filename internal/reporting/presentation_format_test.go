package reporting

import "testing"

// A percentage metric holds percent units, as the grid and KPI tiles show
// it: an EBITDA margin of 67.72 is 67.7%, not 6772.0% (the chat connector's
// chart caption multiplied it by 100).
func TestFormatNumberReadsPercentUnitsAsTheGridDoes(t *testing.T) {
	for _, c := range []struct {
		v    float64
		s    ChartSeries
		want string
	}{
		{67.72, ChartSeries{Format: "percentage", Decimals: 1}, "67.7%"},
		{5, ChartSeries{Format: "percentage"}, "5%"},
		{1250, ChartSeries{Format: "percentage"}, "1,250%"},
		{1250.6, ChartSeries{Format: "currency", Currency: "€ "}, "€1,251"},
		{0.25, ChartSeries{Decimals: 2}, "0.25"},
	} {
		if got := formatNumber(c.v, c.s); got != c.want {
			t.Errorf("formatNumber(%v, %+v) = %q, want %q", c.v, c.s, got, c.want)
		}
	}
	spec := ChartSpec{
		Categories: []Ref{{Name: "North"}, {Name: "South"}},
		Series:     []ChartSeries{{Format: "percentage", Decimals: 1, Values: []*float64{ptr(67.72), ptr(12.5)}}},
	}
	if top, bottom := spec.TopAndBottom(); top != "North 67.7%" || bottom != "South 12.5%" {
		t.Errorf("TopAndBottom = %q, %q; want North 67.7%%, South 12.5%%", top, bottom)
	}
}

func ptr(v float64) *float64 { return &v }
