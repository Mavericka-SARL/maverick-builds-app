package gateway

import (
	"encoding/json"
	"slices"
	"strings"
)

// A grid widget whose context selects a member with members under it ("All
// projects") was sent a cell for every leaf under it, and the console added
// them up for each cell it shows: one figure by month and scenario over 100
// projects was 42,000 cells, 3 MB, to show 420 (2026-11-29). With
// collapse=<dimension ids> (fields=cells, opt-in) the read adds them up
// itself, as the console would, from the very cells it was about to send:
//
//   - a metric that adds up (agg_rule sum): the cells under the selected
//     member are replaced by one cell AT it per combination of the other
//     dimensions — the sum of its leaves' cells, the console's flat sum
//     (PlanningGrid flatValue) done in advance. The answer names these
//     metrics (collapsed), and the console reads that cell where it would
//     have expanded the member into its leaves.
//   - a metric worked out at the aggregate (formula, rate, an evaluated
//     average): the console reads only its cell at the selected member, so
//     the cells under it are left out.
//
// Everything else is sent as before: averages, counts, minimums and maximums
// (not sums of sums), a metric with a total rule on the dimension (first,
// last, none), a metric on other dimensions than the grid's, or in another
// order (its cells are mirrored, keyed otherwise), a metric with any withheld cell (withheld
// totals blank what they reach, member by member), and the time dimension
// (periods are reduced by time_summary). A context with several members
// selected is never asked for.

// collapsedDim is one dimension a read added up at its selected member: the
// member's code, and the sum metrics whose cells under it became one.
type collapsedDim struct {
	Code      string   `json:"code"`
	MetricIDs []string `json:"metric_ids"`
}

// collapseContext applies collapse= to cells (and posted_from, whose keys
// follow them), for each asked dimension that scope pins to a member with
// members under it. dims are the grid's dimensions in the order a cell key
// names them, with the members the console has; metricDims each metric's own
// dimensions. Returns what was added up, by dimension id; nil for nothing.
func collapseContext(asked, rawScope string, cells map[string]float64, postedFrom map[string]string, withheld []string,
	dims []gridDimension, metrics []metricRow, metricDims map[string][]string, pre preCollapsed) map[string]collapsedDim {
	if asked == "" || rawScope == "" || len(cells) == 0 {
		return nil
	}
	var pins map[string]string
	if json.Unmarshal([]byte(rawScope), &pins) != nil || len(pins) == 0 {
		return nil
	}
	gridDims := make([]string, len(dims))
	for i, d := range dims {
		gridDims[i] = d.ID
	}
	// A metric with any withheld cell (or a withheld total) is left as it is.
	withheldMetric := map[string]bool{}
	for _, k := range withheld {
		id, _, _ := strings.Cut(k, ":")
		withheldMetric[id] = true
	}
	var out map[string]collapsedDim
	done := map[string]bool{}
	for _, dimID := range strings.Split(asked, ",") {
		pos := slices.Index(gridDims, dimID)
		if pos < 0 || done[dimID] || pins[dimID] == "" || dims[pos].DimensionType == "time" {
			continue
		}
		done[dimID] = true
		dim, top := dims[pos], pins[dimID]
		under, leaves := descendantsOf(dim, top)
		if len(under) == 0 {
			continue // a leaf: nothing under it
		}
		sums, atAggregate := collapsibleMetrics(dim, gridDims, metrics, metricDims, withheldMetric)
		if len(sums)+len(atAggregate) == 0 {
			continue
		}
		added := map[string]float64{}
		for key, v := range cells {
			metricID, _, _ := strings.Cut(key, ":")
			if pre[dimID][metricID] {
				continue // added up already, in the read (preCollapse)
			}
			sum := sums[metricID]
			if !sum && !atAggregate[metricID] {
				continue
			}
			parts := strings.Split(key, ":")
			if len(parts) != len(gridDims)+1 {
				continue
			}
			code := parts[pos+1]
			switch {
			case under[code]:
				delete(cells, key)
				delete(postedFrom, key)
				if sum && leaves[code] {
					parts[pos+1] = top
					added[strings.Join(parts, ":")] += v
				}
			case sum && code == top:
				// The stored row at the member itself: the console never read
				// a sum there (it added the leaves up); the sum replaces it.
				delete(cells, key)
			}
		}
		for key, v := range added {
			cells[key] = v
		}
		if len(sums) > 0 {
			ids := make([]string, 0, len(sums))
			for id := range sums {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			if out == nil {
				out = map[string]collapsedDim{}
			}
			out[dimID] = collapsedDim{Code: top, MetricIDs: ids}
		}
	}
	return out
}

// collapsibleMetrics are the metrics collapse= adds up over dim (sums) and
// those read only at the selected member (atAggregate): a metric on exactly
// the grid's dimensions in their order (a cell key names its own), totalling
// by adding up on dim, with no withheld cell.
func collapsibleMetrics(dim gridDimension, gridDims []string, metrics []metricRow, metricDims map[string][]string,
	withheldMetric map[string]bool) (sums, atAggregate map[string]bool) {
	sums, atAggregate = map[string]bool{}, map[string]bool{}
	for _, m := range metrics {
		if withheldMetric[m.ID] || !slices.Equal(metricDims[m.ID], gridDims) {
			continue
		}
		if rule := dimTotalRule(dim, m.ID); rule != "" && rule != "sum" {
			continue
		}
		switch {
		case m.AggRule == "sum" && m.Format != "text":
			sums[m.ID] = true
		case isFormulaRule(m.AggRule) || (m.AggRule == "average" && m.AggregateEvaluated):
			atAggregate[m.ID] = true
		}
	}
	return sums, atAggregate
}

// preCollapsed names, by dimension, the metrics whose cells a read loaded
// added up at the selected member already (preCollapse): collapseContext
// leaves their cells as they are and still names them.
type preCollapsed map[string]map[string]bool

// collapseInSQL is what a read can add up in SQL instead of loading every
// leaf: for a cells read with collapse= on one dimension that scope pins to
// a member with members under it, the calculated sum metrics there (inputs
// and the rest are added up as before, by collapseContext) and the leaves
// under the member. The server read all 366,849 leaf cells of an 11-scenario
// quarterly portfolio grid to send 3,458 (O010, 2026-12-14). ok false where
// there is nothing to do.
func collapseInSQL(asked, rawScope string, dims []gridDimension, metrics []metricRow, metricDims map[string][]string) (dimID, top string, leaves []string, sums []string, ok bool) {
	if asked == "" || rawScope == "" || strings.Contains(asked, ",") {
		return "", "", nil, nil, false
	}
	var pins map[string]string
	if json.Unmarshal([]byte(rawScope), &pins) != nil {
		return "", "", nil, nil, false
	}
	gridDims := make([]string, len(dims))
	for i, d := range dims {
		gridDims[i] = d.ID
	}
	pos := slices.Index(gridDims, asked)
	if pos < 0 || pins[asked] == "" || dims[pos].DimensionType == "time" {
		return "", "", nil, nil, false
	}
	dim, top := dims[pos], pins[asked]
	under, leafSet := descendantsOf(dim, top)
	if len(under) == 0 {
		return "", "", nil, nil, false
	}
	calc := map[string]bool{}
	for _, m := range metrics {
		if !m.IsInput && m.Formula != nil {
			calc[m.ID] = true
		}
	}
	sumSet, _ := collapsibleMetrics(dim, gridDims, metrics, metricDims, nil)
	for id := range sumSet {
		if calc[id] {
			sums = append(sums, id)
		}
	}
	if len(sums) == 0 {
		return "", "", nil, nil, false
	}
	for c := range leafSet {
		leaves = append(leaves, c)
	}
	slices.Sort(sums)
	slices.Sort(leaves)
	return asked, top, leaves, sums, true
}

// descendantsOf is every member under code in dim (not code itself), and
// those of them with no member under them: the console's expansion of code
// (collectLeafSources), child by child.
func descendantsOf(dim gridDimension, code string) (under, leaves map[string]bool) {
	children := map[string][]string{}
	for _, m := range dim.Members {
		if m.ParentCode != "" {
			children[m.ParentCode] = append(children[m.ParentCode], m.Code)
		}
	}
	under, leaves = map[string]bool{}, map[string]bool{}
	queue := slices.Clone(children[code])
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if under[c] || c == code {
			continue
		}
		under[c] = true
		if len(children[c]) == 0 {
			leaves[c] = true
		}
		queue = append(queue, children[c]...)
	}
	return under, leaves
}

// dimTotalRule is how metricID totals over dim: its own rule there, else the
// dimension's ("" adds up), as the console reads it (memberTotalRule).
func dimTotalRule(dim gridDimension, metricID string) string {
	if r, ok := dim.MetricRules[metricID]; ok {
		return r
	}
	return dim.TotalRule
}
