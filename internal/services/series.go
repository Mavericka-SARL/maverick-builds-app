package services

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// The bulk read (G1 in docs/ADVISOR_FORECASTING_PLAN.md): every series a job
// needs, in one read, whatever their number. The gateway answers it with the
// grid's own read, made as the person the job runs for — the values a grid
// widget shows them, calculated ones included, nothing a route would refuse
// them — and Shape turns that answer into series along the time dimension.

// SeriesSpec is what a job reads: metrics of one grid, along its time
// dimension, narrowed by members of its other dimensions.
type SeriesSpec struct {
	GridID    string   `json:"grid_id"`
	MetricIDs []string `json:"metric_ids"`
	// TimeDimensionID: the dimension the series run along; empty, the grid's
	// one time dimension.
	TimeDimensionID string `json:"time_dimension_id,omitempty"`
	// Filters narrows dimensions to members: dimension id → member codes, a
	// member with members under it standing for its leaves. A member that
	// does not exist or that the person may not see is refused, never
	// replaced by another.
	Filters map[string][]string `json:"filters,omitempty"`
	// EmptyFor names metrics of MetricIDs whose every leaf cell in the
	// slice is answered, blank ones included (an optimisation's decisions:
	// cells nobody has entered yet are still cells to decide).
	EmptyFor []string `json:"empty_for,omitempty"`
}

// GridDesc is the part of a grid's description (/api/grid meta_only=1,
// fields=grid) Shape reads.
type GridDesc struct {
	RevisionID string       `json:"revision_id"`
	Dimensions []DescDim    `json:"dimensions"`
	Metrics    []DescMetric `json:"metrics"`
}

// DescDim is one of the grid's dimensions, with the members the person sees.
type DescDim struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Label         string       `json:"label,omitempty"`
	DimensionType string       `json:"dimension_type"`
	Members       []DescMember `json:"members"`
}

// DescMember is one member of a dimension.
type DescMember struct {
	Code        string  `json:"code"`
	Label       string  `json:"label"`
	ParentCode  string  `json:"parent_code,omitempty"`
	TimeIndex   *int    `json:"time_index,omitempty"`
	PeriodStart *string `json:"period_start,omitempty"`
	Formula     string  `json:"formula,omitempty"`
}

// DescMetric is one of the grid's metrics.
type DescMetric struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Label        string   `json:"label"`
	IsInput      bool     `json:"is_input"`
	Format       string   `json:"format"`
	AggRule      string   `json:"agg_rule"`
	DimensionIDs []string `json:"dimension_ids,omitempty"`
}

// GridCells is the part of a grid's values (/api/grid fields=cells) Shape
// reads.
type GridCells struct {
	RevisionID    string             `json:"revision_id"`
	Cells         map[string]float64 `json:"cells"`
	Withheld      []string           `json:"withheld,omitempty"`
	RecalcPending bool               `json:"recalc_pending,omitempty"`
}

// Value states.
const (
	StateOK = "ok"
	// StateMissing: no value is stored or calculated there.
	StateMissing = "missing"
	// StateHidden: the value exists but depends on what the person may not
	// see, so it is withheld.
	StateHidden = "hidden"
	// StateNotCalculated: a recalculation that reaches the value has not
	// finished; the value given is the one before it.
	StateNotCalculated = "not_calculated"
)

// SeriesRead is the bulk read's answer.
type SeriesRead struct {
	RevisionID string `json:"revision_id"`
	// ETag names the read: sent back to the changes route, it tells whether
	// anything the read answers for changed since.
	ETag          string         `json:"etag,omitempty"`
	RecalcPending bool           `json:"recalc_pending,omitempty"`
	Time          SeriesTime     `json:"time"`
	Dimensions    []SeriesDim    `json:"dimensions"`
	Metrics       []SeriesMetric `json:"metrics"`
	Series        []Series       `json:"series"`
	Counts        SeriesCounts   `json:"counts"`
}

// SeriesTime is the dimension the series run along, and its periods in order.
type SeriesTime struct {
	DimensionID string `json:"dimension_id"`
	// LineageID is the dimension's identity across revisions.
	LineageID string         `json:"lineage_id,omitempty"`
	Name      string         `json:"name"`
	Periods   []SeriesPeriod `json:"periods"`
}

// SeriesPeriod is one period: a leaf of the time dimension.
type SeriesPeriod struct {
	Code      string `json:"code"`
	LineageID string `json:"lineage_id,omitempty"`
	Label     string `json:"label"`
	Start     string `json:"start,omitempty"`
}

// SeriesDim is a dimension the series are keyed by, with the members the
// person sees (the hierarchy, for totals and reconciliation).
type SeriesDim struct {
	ID        string         `json:"id"`
	LineageID string         `json:"lineage_id,omitempty"`
	Name      string         `json:"name"`
	Label     string         `json:"label,omitempty"`
	Members   []SeriesMember `json:"members"`
}

// SeriesMember is one member of a key dimension.
type SeriesMember struct {
	Code      string `json:"code"`
	LineageID string `json:"lineage_id,omitempty"`
	Label     string `json:"label"`
	Parent    string `json:"parent,omitempty"`
	Leaf      bool   `json:"leaf"`
}

// SeriesMetric is one metric read.
type SeriesMetric struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Label   string `json:"label"`
	IsInput bool   `json:"is_input"`
	Format  string `json:"format,omitempty"`
	AggRule string `json:"agg_rule,omitempty"`
	// LineageID is the metric's identity across revisions.
	LineageID string `json:"lineage_id,omitempty"`
	// DependsOn: the read's other metrics this one's formula reads, directly
	// or through other metrics (a forecast's leakage check).
	DependsOn []string `json:"depends_on,omitempty"`
}

// Series is one metric at one leaf member of each of its other dimensions,
// one value per period. A value that is not StateOK is null in Values, and
// States says why; States is left out when every value is ok.
type Series struct {
	Metric string            `json:"metric"`
	Key    map[string]string `json:"key"`
	Values []*float64        `json:"values"`
	States []string          `json:"states,omitempty"`
}

// SeriesCounts sums up a read.
type SeriesCounts struct {
	Series        int `json:"series"`
	Values        int `json:"values"`
	OK            int `json:"ok"`
	Missing       int `json:"missing"`
	Hidden        int `json:"hidden"`
	NotCalculated int `json:"not_calculated"`
}

// MaxSeriesValues bounds one read: series × periods.
const MaxSeriesValues = 2_000_000

// ReadPlan is what the gateway asks the grid for: the time dimension, the
// metrics and, per dimension, the leaf members the filters stand for.
type ReadPlan struct {
	TimeDim *DescDim
	Metrics []DescMetric
	// Leaves: per filtered dimension, the leaf codes the read keeps.
	Leaves map[string][]string
	// EmptyFor: the metrics whose every leaf cell in the slice gets a series.
	EmptyFor map[string]bool
}

// Plan checks spec against the grid's description and resolves it.
func Plan(spec SeriesSpec, desc GridDesc) (ReadPlan, error) {
	var p ReadPlan
	if len(spec.MetricIDs) == 0 {
		return p, fmt.Errorf("name at least one metric to read")
	}
	dims := map[string]*DescDim{}
	for i := range desc.Dimensions {
		dims[desc.Dimensions[i].ID] = &desc.Dimensions[i]
	}
	if spec.TimeDimensionID != "" {
		d, ok := dims[spec.TimeDimensionID]
		if !ok {
			return p, fmt.Errorf("the time dimension is not one of the grid's dimensions")
		}
		p.TimeDim = d
	} else {
		for i := range desc.Dimensions {
			if desc.Dimensions[i].DimensionType != "time" {
				continue
			}
			if p.TimeDim != nil {
				return p, fmt.Errorf("the grid has more than one time dimension: name the one the series run along (time_dimension_id)")
			}
			p.TimeDim = &desc.Dimensions[i]
		}
		if p.TimeDim == nil {
			return p, fmt.Errorf("the grid has no time dimension: series need one")
		}
	}
	metrics := map[string]DescMetric{}
	for _, m := range desc.Metrics {
		metrics[m.ID] = m
	}
	for _, id := range spec.MetricIDs {
		m, ok := metrics[id]
		if !ok {
			return p, fmt.Errorf("metric %s is not on this grid, or not visible to the person the job runs for", id)
		}
		if m.Format == "text" {
			return p, fmt.Errorf("%s holds text: series are numbers", metricShown(m))
		}
		if own := m.DimensionIDs; len(own) > 0 && !slices.Contains(own, p.TimeDim.ID) {
			return p, fmt.Errorf("%s does not run along %s", metricShown(m), dimShown(*p.TimeDim))
		}
		if !slices.ContainsFunc(p.Metrics, func(x DescMetric) bool { return x.ID == id }) {
			p.Metrics = append(p.Metrics, m)
		}
	}
	for dimID, codes := range spec.Filters {
		d, ok := dims[dimID]
		if !ok {
			return p, fmt.Errorf("a filter names a dimension that is not on this grid")
		}
		if len(codes) == 0 {
			continue
		}
		leaves, err := leavesUnder(*d, codes)
		if err != nil {
			return p, err
		}
		if p.Leaves == nil {
			p.Leaves = map[string][]string{}
		}
		p.Leaves[dimID] = leaves
	}
	for _, id := range spec.EmptyFor {
		if !slices.Contains(spec.MetricIDs, id) {
			return p, fmt.Errorf("empty_for names a metric the read does not ask for")
		}
		if p.EmptyFor == nil {
			p.EmptyFor = map[string]bool{}
		}
		p.EmptyFor[id] = true
	}
	return p, nil
}

func metricShown(m DescMetric) string {
	if m.Label != "" {
		return m.Label
	}
	return m.Name
}

func dimShown(d DescDim) string {
	if d.Label != "" {
		return d.Label
	}
	return d.Name
}

// children maps each member code of d to its children's codes.
func children(d DescDim) map[string][]string {
	out := map[string][]string{}
	for _, m := range d.Members {
		if m.ParentCode != "" {
			out[m.ParentCode] = append(out[m.ParentCode], m.Code)
		}
	}
	return out
}

// leafCodes are d's leaves: members with no member under them, calculated
// members aside.
func leafCodes(d DescDim) map[string]bool {
	kids := children(d)
	out := map[string]bool{}
	for _, m := range d.Members {
		if m.Formula == "" && len(kids[m.Code]) == 0 {
			out[m.Code] = true
		}
	}
	return out
}

// leavesUnder resolves codes of d to the leaves they stand for.
func leavesUnder(d DescDim, codes []string) ([]string, error) {
	known := map[string]DescMember{}
	for _, m := range d.Members {
		known[m.Code] = m
	}
	kids := children(d)
	leaf := leafCodes(d)
	var out []string
	seen := map[string]bool{}
	var walk func(code string)
	walk = func(code string) {
		if seen[code] {
			return
		}
		seen[code] = true
		if leaf[code] {
			out = append(out, code)
			return
		}
		for _, k := range kids[code] {
			walk(k)
		}
	}
	for _, c := range codes {
		m, ok := known[c]
		if !ok {
			return nil, fmt.Errorf("member %q of %s does not exist or is not visible to the person the job runs for", c, dimShown(d))
		}
		if m.Formula != "" {
			return nil, fmt.Errorf("member %q of %s is calculated: series read stored members", c, dimShown(d))
		}
		walk(c)
	}
	sort.Strings(out)
	return out, nil
}

// periods are the time dimension's leaves in time order.
func periods(d DescDim) []SeriesPeriod {
	leaf := leafCodes(d)
	var ms []DescMember
	for _, m := range d.Members {
		if leaf[m.Code] {
			ms = append(ms, m)
		}
	}
	sort.SliceStable(ms, func(i, j int) bool {
		a, b := ms[i], ms[j]
		switch {
		case a.TimeIndex != nil && b.TimeIndex != nil && *a.TimeIndex != *b.TimeIndex:
			return *a.TimeIndex < *b.TimeIndex
		case a.PeriodStart != nil && b.PeriodStart != nil && *a.PeriodStart != *b.PeriodStart:
			return *a.PeriodStart < *b.PeriodStart
		}
		return false
	})
	out := make([]SeriesPeriod, len(ms))
	for i, m := range ms {
		out[i] = SeriesPeriod{Code: m.Code, Label: m.Label}
		if m.PeriodStart != nil {
			out[i].Start = *m.PeriodStart
		}
	}
	return out
}

// Shape turns the grid's answer into series: one per metric and leaf member
// of each of the metric's other dimensions that holds a value or a withheld
// one, with one value per period of the time dimension. Combinations with
// nothing at all are left out (Counts says how many values each state has).
func Shape(p ReadPlan, desc GridDesc, cells GridCells) (SeriesRead, error) {
	out := SeriesRead{RevisionID: cells.RevisionID, RecalcPending: cells.RecalcPending}
	if out.RevisionID == "" {
		out.RevisionID = desc.RevisionID
	}
	gridDims := make([]string, len(desc.Dimensions))
	dims := map[string]DescDim{}
	for i, d := range desc.Dimensions {
		gridDims[i] = d.ID
		dims[d.ID] = d
	}
	per := periods(*p.TimeDim)
	if kept, narrowed := p.Leaves[p.TimeDim.ID]; narrowed {
		// A filter on the time dimension narrows the periods themselves.
		in := map[string]bool{}
		for _, c := range kept {
			in[c] = true
		}
		per = slices.DeleteFunc(per, func(pr SeriesPeriod) bool { return !in[pr.Code] })
	}
	out.Time = SeriesTime{DimensionID: p.TimeDim.ID, Name: dimShown(*p.TimeDim), Periods: per}
	at := make(map[string]int, len(per))
	for i, pr := range per {
		at[pr.Code] = i
	}
	leaves := map[string]map[string]bool{}
	for _, d := range desc.Dimensions {
		leaves[d.ID] = leafCodes(d)
	}
	keep := map[string]map[string]bool{}
	for dimID, codes := range p.Leaves {
		keep[dimID] = map[string]bool{}
		for _, c := range codes {
			keep[dimID][c] = true
		}
	}

	type slot struct {
		s   *Series
		set []bool
	}
	series := map[string]*slot{}
	var order []string
	usedDims := map[string]bool{}
	for _, m := range p.Metrics {
		out.Metrics = append(out.Metrics, SeriesMetric{ID: m.ID, Name: m.Name, Label: m.Label, IsInput: m.IsInput,
			Format: m.Format, AggRule: m.AggRule})
	}
	metricDims := func(m DescMetric) []string {
		if len(m.DimensionIDs) > 0 {
			return m.DimensionIDs
		}
		return gridDims
	}
	// place puts one cell's value (or its absence) into its series.
	place := func(m DescMetric, codes []string, v *float64, state string) error {
		own := metricDims(m)
		if len(codes) != len(own) {
			return nil // not a cell of this metric's shape: a total, or another layout
		}
		key := map[string]string{}
		pos := -1
		for i, dimID := range own {
			code := codes[i]
			if !leaves[dimID][code] {
				return nil // a total's cell, not a leaf's
			}
			if ks, narrowed := keep[dimID]; narrowed && !ks[code] {
				return nil
			}
			if dimID == p.TimeDim.ID {
				i, ok := at[code]
				if !ok {
					return nil
				}
				pos = i
				continue
			}
			key[dimID] = code
		}
		if pos < 0 {
			return nil
		}
		id := m.ID + "\x00" + joinKey(own, key)
		sl, ok := series[id]
		if !ok {
			if (len(series)+1)*len(per) > MaxSeriesValues {
				return fmt.Errorf("the read holds more than %d values: narrow it with filters or fewer metrics", MaxSeriesValues)
			}
			sl = &slot{s: &Series{Metric: m.ID, Key: key, Values: make([]*float64, len(per)), States: make([]string, len(per))},
				set: make([]bool, len(per))}
			series[id] = sl
			order = append(order, id)
			for dimID := range key {
				usedDims[dimID] = true
			}
		}
		sl.s.Values[pos] = v
		sl.s.States[pos] = state
		sl.set[pos] = true
		return nil
	}
	byID := map[string]DescMetric{}
	for _, m := range p.Metrics {
		byID[m.ID] = m
	}
	split := func(k string) (DescMetric, []string, bool) {
		parts := strings.Split(k, ":")
		m, ok := byID[parts[0]]
		return m, parts[1:], ok
	}
	for k, v := range cells.Cells {
		m, codes, ok := split(k)
		if !ok {
			continue
		}
		state := StateOK
		if cells.RecalcPending && !m.IsInput {
			state = StateNotCalculated
		}
		val := v
		if err := place(m, codes, &val, state); err != nil {
			return out, err
		}
	}
	for _, k := range cells.Withheld {
		m, codes, ok := split(k)
		if !ok || len(codes) == 0 {
			continue
		}
		if err := place(m, codes, nil, StateHidden); err != nil {
			return out, err
		}
	}
	// Every leaf cell of an EmptyFor metric in the slice, blank or not.
	for _, m := range p.Metrics {
		if !p.EmptyFor[m.ID] {
			continue
		}
		own := metricDims(m)
		var keyDims []string
		var choices [][]string
		combos := 1
		for _, dimID := range own {
			if dimID == p.TimeDim.ID {
				continue
			}
			var codes []string
			for _, mem := range dims[dimID].Members {
				if !leaves[dimID][mem.Code] {
					continue
				}
				if ks, narrowed := keep[dimID]; narrowed && !ks[mem.Code] {
					continue
				}
				codes = append(codes, mem.Code)
			}
			keyDims = append(keyDims, dimID)
			choices = append(choices, codes)
			combos *= len(codes)
		}
		if combos*len(per) > MaxSeriesValues {
			return out, fmt.Errorf("the read holds more than %d values: narrow it with filters or fewer metrics", MaxSeriesValues)
		}
		idx := make([]int, len(keyDims))
		for n := 0; n < combos; n++ {
			key := map[string]string{}
			for i, d := range keyDims {
				key[d] = choices[i][idx[i]]
			}
			for i := len(idx) - 1; i >= 0; i-- {
				if idx[i]++; idx[i] < len(choices[i]) {
					break
				}
				idx[i] = 0
			}
			id := m.ID + "\x00" + joinKey(own, key)
			if _, ok := series[id]; ok {
				continue
			}
			if (len(series)+1)*len(per) > MaxSeriesValues {
				return out, fmt.Errorf("the read holds more than %d values: narrow it with filters or fewer metrics", MaxSeriesValues)
			}
			series[id] = &slot{s: &Series{Metric: m.ID, Key: key, Values: make([]*float64, len(per)), States: make([]string, len(per))},
				set: make([]bool, len(per))}
			order = append(order, id)
			for _, d := range keyDims {
				usedDims[d] = true
			}
		}
	}
	sort.Strings(order)
	out.Series = make([]Series, 0, len(order))
	for _, id := range order {
		sl := series[id]
		allOK := true
		for i := range sl.s.States {
			if !sl.set[i] {
				sl.s.States[i] = StateMissing
			}
			switch sl.s.States[i] {
			case StateOK:
				out.Counts.OK++
			case StateMissing:
				out.Counts.Missing++
			case StateHidden:
				out.Counts.Hidden++
			case StateNotCalculated:
				out.Counts.NotCalculated++
			}
			if sl.s.States[i] != StateOK {
				allOK = false
			}
			if sl.s.States[i] != StateOK && sl.s.States[i] != StateNotCalculated {
				sl.s.Values[i] = nil
			}
		}
		if allOK {
			sl.s.States = nil
		}
		out.Series = append(out.Series, *sl.s)
	}
	out.Counts.Series = len(out.Series)
	out.Counts.Values = len(out.Series) * len(per)
	for _, d := range desc.Dimensions {
		if !usedDims[d.ID] {
			continue
		}
		sd := SeriesDim{ID: d.ID, Name: d.Name, Label: d.Label}
		for _, m := range d.Members {
			if m.Formula != "" {
				continue
			}
			sd.Members = append(sd.Members, SeriesMember{Code: m.Code, Label: m.Label, Parent: m.ParentCode, Leaf: leaves[d.ID][m.Code]})
		}
		out.Dimensions = append(out.Dimensions, sd)
	}
	if out.Dimensions == nil {
		out.Dimensions = []SeriesDim{}
	}
	return out, nil
}

// joinKey is a series' key in its metric's dimension order.
func joinKey(own []string, key map[string]string) string {
	var b strings.Builder
	for _, d := range own {
		if c, ok := key[d]; ok {
			b.WriteString(d)
			b.WriteByte('=')
			b.WriteString(c)
			b.WriteByte(';')
		}
	}
	return b.String()
}

// Digest names a read's values: its periods and, per series, the metric,
// the members and each value with its state. Two reads with the same
// digest answered the same values.
func (r *SeriesRead) Digest() string {
	type one struct {
		Metric string            `json:"m"`
		Key    map[string]string `json:"k"`
		Values []*float64        `json:"v"`
		States []string          `json:"s,omitempty"`
	}
	all := make([]one, 0, len(r.Series))
	for _, s := range r.Series {
		all = append(all, one(s))
	}
	keyOf := func(o one) string {
		parts := make([]string, 0, len(o.Key)+1)
		parts = append(parts, o.Metric)
		for d, c := range o.Key {
			parts = append(parts, d+"="+c)
		}
		sort.Strings(parts[1:])
		return strings.Join(parts, "|")
	}
	sort.Slice(all, func(i, j int) bool { return keyOf(all[i]) < keyOf(all[j]) })
	periods := make([]string, 0, len(r.Time.Periods))
	for _, p := range r.Time.Periods {
		periods = append(periods, p.Code)
	}
	raw, _ := json.Marshal(map[string]any{"p": periods, "s": all})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
