package calculation

import "testing"

// TestReadsChangedProperty: a member-property pass starts from a metric only
// when it can read what changed — a property among those changed, or the
// dimension other than through a property. A cost line's quantity changed:
// a SUMIFS over its project property, and a phasing reading its start date,
// are no starting points; a reader of its quantity, of PARENT or of the
// dimension itself is; nil changed properties start from every reader.
func TestReadsChangedProperty(t *testing.T) {
	for _, c := range []struct {
		formula string
		props   []string
		want    bool
	}{
		{`SUMIFS(cl_amount, cost_line.project, project)`, []string{"quantity"}, false},
		{`SUMIFS(cl_amount, cost_line.project, project)`, []string{"project"}, true},
		{`cost_line.quantity * cl_price`, []string{"quantity"}, true},
		{`IF(cost_line.start_date > 0, cl_amount, 0)`, []string{"quantity"}, false},
		{`IF(cost_line.start_date > 0, cl_amount, 0)`, []string{"quantity", "start_date"}, true},
		{`LOOKUP(cl_amount, cost_line, "CL-0001")`, []string{"quantity"}, true},
		{`cl_amount * 2`, nil, true},
		{`cl_amount * 2`, []string{}, false},
	} {
		def := &MetricDef{Name: "m", Formula: c.formula}
		if got := readsChangedProperty(def, "cost_line", c.props); got != c.want {
			t.Errorf("%s with %v changed: %v, want %v", c.formula, c.props, got, c.want)
		}
	}
}
