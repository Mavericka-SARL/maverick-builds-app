package reporting

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

// SourceRef names the grid or form a result was read from.
type SourceRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Completeness says how much of what was asked for a result holds.
type Completeness struct {
	// Complete: the rows are every row the query matches for you.
	Complete bool `json:"complete"`
	Returned int  `json:"returned"`
	// NextCursor continues the result where it stopped.
	NextCursor string `json:"next_cursor,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Value is one number as the engine resolved it. State tells a real zero
// from a value that is not there: "ok", "no_value" (nothing recorded or
// calculable), "withheld" (it depends on data hidden from you), or "absent"
// (no value, or withheld — a source that does not tell the two apart).
type Value struct {
	Value *float64 `json:"value"`
	// Text is the value of a text metric, or the member a pick-list cell
	// holds ("Enabled (ENABLED)"); Value is then empty. A pick-list is stored
	// as its member's key, a large number that means nothing to a reader,
	// and a text metric has no number at all: both were served as numbers
	// (the key; 0 for a text) until 2026-11-13.
	Text  *string `json:"text,omitempty"`
	State string  `json:"state"`
}

func textValue(t string) Value { return Value{Text: &t, State: "ok"} }

func okValue(v float64) Value { return Value{Value: &v, State: "ok"} }

// GridSummary is a readable grid.
type GridSummary struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Dimensions  []Ref    `json:"dimensions"`
	MetricCount int      `json:"metric_count"`
	Rollup      bool     `json:"rollup,omitempty"`
	Operations  []string `json:"operations"`
}

// Ref is an id and its name.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var gridOperations = []string{"describe_source", "list_members", "query_grid"}

// ListGrids lists the grids of p the person can read (GET /api/grids).
func (s *Session) ListGrids(ctx context.Context, p Pinned, search string) ([]GridSummary, error) {
	var grids []struct {
		ID                 string  `json:"id"`
		Name               string  `json:"name"`
		RevisionID         string  `json:"revision_id"`
		Dimensions         []Ref   `json:"dimensions"`
		MetricCount        int     `json:"metric_count"`
		RollupSourceGridID *string `json:"rollup_source_grid_id"`
	}
	if _, err := s.get(ctx, "grids", p.request("/api/grids", url.Values{"revision_id": {p.RevisionID}}), &grids); err != nil {
		return nil, err
	}
	out := []GridSummary{}
	for _, g := range grids {
		if g.RevisionID != p.RevisionID || !matches(search, g.Name) {
			continue
		}
		out = append(out, GridSummary{
			ID: g.ID, Name: g.Name, Dimensions: g.Dimensions, MetricCount: g.MetricCount,
			Rollup: g.RollupSourceGridID != nil, Operations: gridOperations,
		})
	}
	return out, nil
}

// gridMetaResponse is the part of /api/grid?meta_only=1 read here. It is
// the person's own view: hidden members and metrics are already gone.
type gridMetaResponse struct {
	RevisionID string       `json:"revision_id"`
	Metrics    []gridMetric `json:"metrics"`
	Dimensions []struct {
		ID              string   `json:"id"`
		Name            string   `json:"name"`
		DimensionType   string   `json:"dimension_type"`
		TimeGranularity *string  `json:"time_granularity"`
		Members         []member `json:"members"`
	} `json:"dimensions"`
}

type gridMetric struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Label          string `json:"label"`
	IsInput        bool   `json:"is_input"`
	AggRule        string `json:"agg_rule"`
	Format         string `json:"format"`
	FormatDecimals int    `json:"format_decimals"`
	FormatCurrency string `json:"format_currency"`
	// BlankAsZero: an input whose blank reads as 0 (migration 227).
	BlankAsZero bool `json:"blank_as_zero"`
	// PercentFraction: a percentage of a model holding fractions (0.25 is
	// 25%, migration 208). The connector reads and writes percentages in
	// percent units whatever the model holds: shown(), and written ÷100.
	PercentFraction bool     `json:"percent_fraction"`
	TimeSummary     string   `json:"time_summary"`
	Readonly        bool     `json:"readonly"`
	DimensionIDs    []string `json:"dimension_ids"`
	// InputRules: the values an input metric's cells accept; absent when any.
	InputRules json.RawMessage `json:"input_rules"`
	// PicklistOptions: the members a pick-list metric's cells hold, by key.
	PicklistOptions []struct {
		Key   float64 `json:"key"`
		Code  string  `json:"code"`
		Label string  `json:"label"`
	} `json:"picklist_options"`
}

// textual says whether m's values are words, not numbers: a text metric or a pick-list.
func (m gridMetric) textual() bool { return m.Format == "text" || m.Format == "picklist" }

// shown is v as the connector answers it: a percentage in percent units
// (25 for 25%), as every percentage reads there, also where the model holds
// it as a fraction.
func (m gridMetric) shown(v float64) Value {
	if m.Format == "percentage" && m.PercentFraction {
		v *= 100
	}
	return okValue(v)
}

// picked is the member a pick-list cell's stored key stands for.
func (m gridMetric) picked(key float64) (Value, bool) {
	if key == 0 {
		return Value{State: "no_value"}, true
	}
	for _, o := range m.PicklistOptions {
		if o.Key == key {
			label := o.Label
			if label == "" {
				label = o.Code
			}
			if o.Code != "" && o.Code != label {
				label += " (" + o.Code + ")"
			}
			return textValue(label), true
		}
	}
	return Value{}, false
}

// subtree is code and every member under it, in members' hierarchy.
func subtree(members []member, code string) map[string]bool {
	children := map[string][]string{}
	for _, m := range members {
		if m.ParentCode != "" {
			children[m.ParentCode] = append(children[m.ParentCode], m.Code)
		}
	}
	out := map[string]bool{code: true}
	for stack := []string{code}; len(stack) > 0; {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, k := range children[c] {
			if !out[k] {
				out[k] = true
				stack = append(stack, k)
			}
		}
	}
	return out
}

type member struct {
	Code        string  `json:"code"`
	Label       string  `json:"label"`
	ParentCode  string  `json:"parent_code"`
	PeriodStart *string `json:"period_start"`
	PeriodEnd   *string `json:"period_end"`
	Readonly    bool    `json:"readonly"`
}

// grid is a readable grid of p with the person's view of it.
type grid struct {
	summary GridSummary
	meta    gridMetaResponse
}

func (g *grid) dimension(id string) (int, bool) {
	for i, d := range g.meta.Dimensions {
		if d.ID == id {
			return i, true
		}
	}
	return 0, false
}

func (s *Session) loadGrid(ctx context.Context, p Pinned, gridID string) (*grid, error) {
	grids, err := s.ListGrids(ctx, p, "")
	if err != nil {
		return nil, err
	}
	g := &grid{}
	found := false
	for _, sum := range grids {
		if sum.ID == gridID {
			g.summary, found = sum, true
			break
		}
	}
	if !found {
		return nil, notFound("grid")
	}
	q := url.Values{"grid_def_id": {gridID}, "meta_only": {"1"}, "revision_id": {p.RevisionID}}
	if _, err := s.get(ctx, "grid", p.request("/api/grid", q), &g.meta); err != nil {
		return nil, err
	}
	if g.meta.RevisionID != p.RevisionID {
		return nil, notFound("grid")
	}
	return g, nil
}

// MetricInfo describes a metric as the person may read it. Formulas are
// not included: they can name metrics hidden from the reader.
type MetricInfo struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Label        string   `json:"label"`
	Kind         string   `json:"kind"`
	Aggregation  string   `json:"aggregation"`
	TimeSummary  string   `json:"time_summary,omitempty"`
	Format       string   `json:"format"`
	Decimals     int      `json:"decimals"`
	Currency     string   `json:"currency,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty"`
	DimensionIDs []string `json:"dimension_ids,omitempty"`
	// InputRules: the values an input metric's cells accept — {"min": n,
	// "max": n, "whole": true}, any of them; write_cells refuses others.
	InputRules json.RawMessage `json:"input_rules,omitempty"`
	// BlankAsZero: the developer said an empty cell of this input means
	// none (a month without a promotion): reads give it as 0, not absent.
	BlankAsZero bool `json:"blank_as_zero,omitempty"`
}

// DimensionInfo describes a grid dimension.
type DimensionInfo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	TimeGranularity string `json:"time_granularity,omitempty"`
	MemberCount     int    `json:"member_count"`
}

// GridDescription is describe_source for a grid.
type GridDescription struct {
	Context    Pinned          `json:"context"`
	Source     SourceRef       `json:"source"`
	Metrics    []MetricInfo    `json:"metrics"`
	Dimensions []DimensionInfo `json:"dimensions"`
	Rollup     bool            `json:"rollup,omitempty"`
	Operations []string        `json:"operations"`
	Notes      []string        `json:"notes"`
}

// DescribeGrid describes gridID's metrics and dimensions.
func (s *Session) DescribeGrid(ctx context.Context, p Pinned, gridID string) (*GridDescription, error) {
	g, err := s.loadGrid(ctx, p, gridID)
	if err != nil {
		return nil, err
	}
	d := &GridDescription{
		Context: p, Source: SourceRef{Kind: "grid", ID: gridID, Name: g.summary.Name},
		Metrics: []MetricInfo{}, Dimensions: []DimensionInfo{},
		Rollup: g.summary.Rollup, Operations: gridOperations,
		Notes: []string{
			"Values come from the engine: inputs roll up by each metric's aggregation and time summary, formulas are evaluated by the engine. Ratios, averages and balances are not additive — query the total you need instead of adding rows.",
		},
	}
	for _, m := range g.meta.Metrics {
		kind := "calculated"
		if m.IsInput {
			kind = "input"
		}
		d.Metrics = append(d.Metrics, MetricInfo{
			ID: m.ID, Name: m.Name, Label: m.Label, Kind: kind, Aggregation: m.AggRule, TimeSummary: m.TimeSummary,
			Format: m.Format, Decimals: m.FormatDecimals, Currency: m.FormatCurrency, ReadOnly: m.Readonly,
			DimensionIDs: m.DimensionIDs, InputRules: m.InputRules, BlankAsZero: m.IsInput && m.BlankAsZero,
		})
	}
	for _, dim := range g.meta.Dimensions {
		info := DimensionInfo{ID: dim.ID, Name: dim.Name, Type: dim.DimensionType, MemberCount: len(dim.Members)}
		if dim.TimeGranularity != nil {
			info.TimeGranularity = *dim.TimeGranularity
		}
		d.Dimensions = append(d.Dimensions, info)
	}
	return d, nil
}

// MemberInfo is a dimension member the person may see.
type MemberInfo struct {
	Code        string `json:"code"`
	Label       string `json:"label"`
	ParentCode  string `json:"parent_code,omitempty"`
	Leaf        bool   `json:"leaf"`
	PeriodStart string `json:"period_start,omitempty"`
	PeriodEnd   string `json:"period_end,omitempty"`
	ReadOnly    bool   `json:"read_only,omitempty"`
}

// MemberPage is list_members' result.
type MemberPage struct {
	Context   Pinned       `json:"context"`
	Source    SourceRef    `json:"source"`
	Dimension Ref          `json:"dimension"`
	Members   []MemberInfo `json:"members"`
	Completeness
}

// MemberQuery selects members of one grid dimension.
type MemberQuery struct {
	GridID, DimensionID string
	Search, ParentCode  string
	Limit               int
	Cursor              string
}

// ListMembers pages through the members of one grid dimension the person
// may see, in the dimension's own order (calendar order for time).
func (s *Session) ListMembers(ctx context.Context, p Pinned, q MemberQuery) (*MemberPage, error) {
	g, err := s.loadGrid(ctx, p, q.GridID)
	if err != nil {
		return nil, err
	}
	i, ok := g.dimension(q.DimensionID)
	if !ok {
		return nil, invalid("dimension %s is not a dimension of this grid; describe_source lists them", q.DimensionID)
	}
	dim := g.meta.Dimensions[i]
	limit := clampLimit(q.Limit, 200, 1000)
	key := queryKey("list_members", p, q.GridID, q.DimensionID, q.Search, q.ParentCode)
	offset := 0
	if q.Cursor != "" {
		st, err := s.s.cursors.open(q.Cursor, s.subject, key, s.s.now())
		if err != nil {
			return nil, err
		}
		offset = st.Offset
	}
	parents := map[string]bool{}
	for _, m := range dim.Members {
		if m.ParentCode != "" {
			parents[m.ParentCode] = true
		}
	}
	var all []MemberInfo
	for _, m := range dim.Members {
		if q.ParentCode != "" && m.ParentCode != q.ParentCode {
			continue
		}
		if !matches(q.Search, m.Code, m.Label) {
			continue
		}
		info := MemberInfo{Code: m.Code, Label: m.Label, ParentCode: m.ParentCode, Leaf: !parents[m.Code], ReadOnly: m.Readonly}
		if m.PeriodStart != nil {
			info.PeriodStart = *m.PeriodStart
		}
		if m.PeriodEnd != nil {
			info.PeriodEnd = *m.PeriodEnd
		}
		all = append(all, info)
	}
	page := &MemberPage{
		Context: p, Source: SourceRef{Kind: "grid", ID: q.GridID, Name: g.summary.Name},
		Dimension: Ref{ID: dim.ID, Name: dim.Name}, Members: []MemberInfo{},
	}
	if offset < len(all) {
		end := min(offset+limit, len(all))
		page.Members = all[offset:end]
		if end < len(all) {
			page.NextCursor = s.s.cursors.seal(cursorState{Subject: s.subject, Query: key, Offset: end}, s.s.now())
		}
	}
	page.Returned = len(page.Members)
	page.Complete = page.NextCursor == "" && offset == 0
	return page, nil
}

// GridQuery is query_grid's input.
type GridQuery struct {
	GridID    string
	MetricIDs []string
	// Filters fix dimensions to one member each (dimension id → member
	// code). A parent member covers its whole subtree.
	Filters map[string]string
	// GroupBy is the dimension the values are broken down by; empty asks
	// for one total per metric.
	GroupBy string
	// ThenBy are further dimensions each group is broken down by: one row
	// per combination of their members and GroupBy's.
	ThenBy []string
	// LeavesOnly keeps only the group-by dimension's leaf members (no
	// parent subtotals beside their children).
	LeavesOnly bool
}

// GridResult is query_grid's result: one row per metric (no group-by) or
// per member of the group-by dimension, values resolved by the engine.
type GridResult struct {
	Context Pinned    `json:"context"`
	Source  SourceRef `json:"source"`
	Metrics []Ref     `json:"metrics"`
	Filters []Filter  `json:"filters"`
	GroupBy *Ref      `json:"group_by,omitempty"`
	ThenBy  []Ref     `json:"then_by,omitempty"`
	// LeavesOnly: the breakdown holds leaf members only.
	LeavesOnly bool     `json:"leaves_only,omitempty"`
	Columns    []Column `json:"columns"`
	Rows       []Row    `json:"rows"`
	ReadAt     string   `json:"read_at"`
	Completeness
	Notes []string `json:"notes,omitempty"`
}

// Filter is an applied filter with its readable names.
type Filter struct {
	DimensionID   string `json:"dimension_id"`
	DimensionName string `json:"dimension_name"`
	MemberCode    string `json:"member_code"`
	MemberLabel   string `json:"member_label"`
}

// Column describes a result column.
type Column struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Format   string `json:"format,omitempty"`
	Decimals int    `json:"decimals,omitempty"`
	Currency string `json:"currency,omitempty"`
	Unit     string `json:"unit,omitempty"`
}

// Row is one result row keyed by column id; number columns hold a Value.
type Row map[string]any

const maxGroupMembers = 500

// maxGroupReads bounds the reads of one breakdown by several dimensions:
// one per combination of the outer dimensions' members, and per five metrics.
const maxGroupReads = 120

// memberKeys are the row keys naming the k-th dimension broken down by:
// member_code and member for group_by, member_code_2 and member_2 for the
// first of then_by, and so on.
func memberKeys(k int) (code, label string) {
	if k == 0 {
		return "member_code", "member"
	}
	return fmt.Sprintf("member_code_%d", k+1), fmt.Sprintf("member_%d", k+1)
}

// memberColumns is how many leading columns of a result name its members:
// two per dimension broken down by.
func memberColumns(res *GridResult) int {
	if res.GroupBy == nil {
		return 0
	}
	return 2 * (1 + len(res.ThenBy))
}

// QueryGrid reads metric values of a grid: engine totals for the filtered
// slice, or the engine's per-member values along one dimension.
func (s *Session) QueryGrid(ctx context.Context, p Pinned, q GridQuery) (*GridResult, error) {
	g, err := s.loadGrid(ctx, p, q.GridID)
	if err != nil {
		return nil, err
	}
	res := &GridResult{
		Context: p, Source: SourceRef{Kind: "grid", ID: q.GridID, Name: g.summary.Name},
		Metrics: []Ref{}, Filters: []Filter{}, Rows: []Row{},
	}

	// Metrics: every one requested must be one the person sees in this grid.
	type metricCol struct {
		ref  Ref
		col  Column
		meta gridMetric
	}
	var metrics []metricCol
	byID := map[string]int{}
	for i, m := range g.meta.Metrics {
		byID[m.ID] = i
	}
	ids := q.MetricIDs
	if len(ids) == 0 {
		for _, m := range g.meta.Metrics {
			ids = append(ids, m.ID)
		}
		if len(ids) > 20 {
			ids = ids[:20]
			res.Notes = append(res.Notes, "only the first 20 metrics were read; name metric_ids to read others")
		}
	}
	for _, id := range ids {
		i, ok := byID[id]
		if !ok {
			return nil, invalid("metric %s is not available in this grid; describe_source lists the metrics you can read", id)
		}
		m := g.meta.Metrics[i]
		label := m.Label
		if label == "" {
			label = m.Name
		}
		typ := "number"
		if m.textual() {
			typ = "string"
		}
		metrics = append(metrics, metricCol{
			ref:  Ref{ID: m.ID, Name: label},
			col:  Column{ID: m.ID, Label: label, Type: typ, Format: m.Format, Decimals: m.FormatDecimals, Currency: m.FormatCurrency},
			meta: m,
		})
		res.Metrics = append(res.Metrics, Ref{ID: m.ID, Name: label})
		if m.IsInput && m.BlankAsZero {
			res.Notes = append(res.Notes, fmt.Sprintf("%s: an empty cell means none (the developer's setting), so it reads as 0, not absent", label))
		}
	}

	// Filters: a dimension of the grid and a member the person sees in it,
	// both checked here — the engine would substitute a visible member for
	// a hidden one, and report another slice under this one's name.
	for dimID, code := range q.Filters {
		i, ok := g.dimension(dimID)
		if !ok {
			return nil, invalid("dimension %s is not a dimension of this grid", dimID)
		}
		dim := g.meta.Dimensions[i]
		idx := slices.IndexFunc(dim.Members, func(m member) bool { return m.Code == code })
		if idx < 0 {
			return nil, invalid("member %q is not available in dimension %s; list_members lists the members you can read", code, dim.Name)
		}
		res.Filters = append(res.Filters, Filter{DimensionID: dimID, DimensionName: dim.Name, MemberCode: code, MemberLabel: dim.Members[idx].Label})
	}
	slices.SortFunc(res.Filters, func(a, b Filter) int { return strings.Compare(a.DimensionName, b.DimensionName) })
	scope, _ := json.Marshal(q.Filters)

	if q.GroupBy == "" && len(q.ThenBy) > 0 {
		return nil, invalid("then_by breaks each group of group_by down further: give group_by first")
	}
	if q.GroupBy == "" {
		res.Columns = []Column{{ID: "metric", Label: "Metric", Type: "string"}, {ID: "value", Label: "Value", Type: "number"}}
		var totals struct {
			RevisionID string             `json:"revision_id"`
			Totals     map[string]float64 `json:"totals"`
			Withheld   []string           `json:"withheld"`
		}
		qv := url.Values{"grid_def_id": {q.GridID}, "totals_only": {"1"}, "revision_id": {p.RevisionID}}
		if len(q.Filters) > 0 {
			qv.Set("scope", string(scope))
		}
		if _, err := s.get(ctx, "grid", p.request("/api/grid", qv), &totals); err != nil {
			return nil, err
		}
		if totals.RevisionID != p.RevisionID {
			return nil, notFound("grid")
		}
		// A text metric's words come only with the cells of one member of
		// every dimension: read them when the filters pin every dimension.
		var texts map[string]string
		pinned := make([]string, 0, len(g.meta.Dimensions))
		for _, d := range g.meta.Dimensions {
			if code, ok := q.Filters[d.ID]; ok {
				pinned = append(pinned, code)
			}
		}
		if len(pinned) == len(g.meta.Dimensions) && slices.ContainsFunc(metrics, func(m metricCol) bool { return m.meta.Format == "text" }) {
			var full struct {
				Texts map[string]string `json:"texts"`
			}
			fv := url.Values{"grid_def_id": {q.GridID}, "revision_id": {p.RevisionID}}
			if len(q.Filters) > 0 {
				fv.Set("scope", string(scope))
			}
			if _, err := s.get(ctx, "grid", p.request("/api/grid", fv), &full); err != nil {
				return nil, err
			}
			texts = full.Texts
		}
		for _, m := range metrics {
			v := Value{State: "no_value"}
			switch {
			case slices.Contains(totals.Withheld, m.ref.ID):
				v = Value{State: "withheld"}
			case m.meta.Format == "text":
				key := m.ref.ID
				if len(pinned) > 0 {
					key += ":" + strings.Join(pinned, ":")
				}
				if t, ok := texts[key]; ok && len(pinned) == len(g.meta.Dimensions) {
					v = textValue(t)
				}
			case m.meta.Format == "picklist":
				if t, ok := totals.Totals[m.ref.ID]; ok {
					if pv, ok := m.meta.picked(t); ok {
						v = pv
					}
				}
			default:
				if t, ok := totals.Totals[m.ref.ID]; ok {
					v = m.meta.shown(t)
				} else if m.meta.IsInput && m.meta.BlankAsZero {
					v = m.meta.shown(0) // nothing recorded in the slice: none
				}
			}
			res.Rows = append(res.Rows, Row{"metric_id": m.ref.ID, "metric": m.ref.Name, "value": v,
				"format": m.col.Format, "currency": m.col.Currency})
		}
	} else {
		// The dimensions broken down by: group_by, then then_by in order.
		// One row per combination of their members.
		grouped := append([]string{q.GroupBy}, q.ThenBy...)
		dimAt := make([]int, len(grouped))
		for k, id := range grouped {
			i, ok := g.dimension(id)
			if !ok {
				field := "group_by"
				if k > 0 {
					field = "then_by"
				}
				return nil, invalid("%s %s is not a dimension of this grid", field, id)
			}
			if slices.Contains(grouped[:k], id) {
				return nil, invalid("%s is broken down by twice", g.meta.Dimensions[i].Name)
			}
			dimAt[k] = i
		}
		// Every read is pinned to the filters. A dimension both filtered and
		// broken down by, as a person reads "2026 by month" or "beverages
		// by product", has rows for the filtered member and those under it
		// (with leaves_only, the leaves under it).
		pins := map[string]string{}
		maps.Copy(pins, q.Filters)
		under := make([]map[string]bool, len(grouped))
		for k, i := range dimAt {
			dim := g.meta.Dimensions[i]
			if within, filtered := q.Filters[dim.ID]; filtered {
				under[k] = subtree(dim.Members, within)
				delete(pins, dim.ID)
				res.Notes = append(res.Notes, fmt.Sprintf("%s is both filtered and grouped by: the rows are %s and the members under it.", dim.Name, within))
			}
		}
		var names []string
		for k, i := range dimAt {
			dim := g.meta.Dimensions[i]
			if k == 0 {
				res.GroupBy = &Ref{ID: dim.ID, Name: dim.Name}
			} else {
				res.ThenBy = append(res.ThenBy, Ref{ID: dim.ID, Name: dim.Name})
			}
			code, label := memberKeys(k)
			res.Columns = append(res.Columns, Column{ID: code, Label: dim.Name + " code", Type: "string"}, Column{ID: label, Label: dim.Name, Type: "string"})
			names = append(names, dim.Name)
		}
		res.LeavesOnly = q.LeavesOnly
		for _, m := range metrics {
			res.Columns = append(res.Columns, m.col)
		}
		type category struct {
			Key   string `json:"key"`
			Label string `json:"label"`
		}
		type seriesRead struct {
			Categories []category `json:"categories"`
			Series     []struct {
				MetricID string     `json:"metric_id"`
				Values   []*float64 `json:"values"`
			} `json:"series"`
			Context map[string]string `json:"context"`
		}
		// read breaks dimension dimID down for batch, pinned to at: the
		// engine's totals per member, as a dashboard's chart reads them.
		read := func(dimID string, at map[string]string, batch []metricCol) (*seriesRead, error) {
			ids := make([]string, len(batch))
			for k, m := range batch {
				ids[k] = m.ref.ID
			}
			qv := url.Values{
				"grid_def_id": {q.GridID}, "revision_id": {p.RevisionID}, "chart_type": {"bar"},
				"dimension_id": {dimID}, "metric_ids": {strings.Join(ids, ",")},
			}
			if len(at) > 0 {
				raw, _ := json.Marshal(at)
				qv.Set("context", string(raw))
			}
			if q.LeavesOnly {
				qv.Set("hide_rollup_members", "1")
			}
			var out seriesRead
			if _, err := s.get(ctx, "grid", p.request("/api/grid/series", qv), &out); err != nil {
				return nil, err
			}
			for d, want := range at {
				if out.Context[d] != want {
					return nil, invalid("a filter could not be applied as given; run describe_source and list_members again")
				}
			}
			return &out, nil
		}
		kept := func(k int, cats []category) []category {
			if under[k] == nil {
				return cats
			}
			var out []category
			for _, c := range cats {
				if under[k][c.Key] {
					out = append(out, c)
				}
			}
			return out
		}
		// With more than one dimension, each one's members are read first;
		// the innermost read then breaks down the one with the most, so the
		// fewest reads cover every combination.
		members := make([][]category, len(grouped))
		inner, combos := 0, 0
		if len(grouped) > 1 {
			if len(metrics) == 0 {
				return nil, invalid("this grid has no metric to read")
			}
			combos = 1
			for k, i := range dimAt {
				out, err := read(g.meta.Dimensions[i].ID, pins, metrics[:1])
				if err != nil {
					return nil, err
				}
				members[k] = kept(k, out.Categories)
				if len(members[k]) > len(members[inner]) {
					inner = k
				}
				combos *= len(members[k])
			}
			if combos > maxGroupMembers {
				return nil, invalid("%s have %d combinations here (at most %d); filter them or set leaves_only", strings.Join(names, " × "), combos, maxGroupMembers)
			}
			if reads := combos / max(len(members[inner]), 1) * ((len(metrics) + 4) / 5); reads > maxGroupReads {
				return nil, invalid("%s need %d reads here (at most %d); filter a dimension or set leaves_only", strings.Join(names, " × "), reads, maxGroupReads)
			}
		}
		rows := map[string]Row{}
		var order []string
		pos := make([]int, len(grouped)) // the outer dimensions' members, as an odometer
		for len(grouped) == 1 || combos > 0 {
			at := maps.Clone(pins)
			if len(grouped) > 1 {
				for k, i := range dimAt {
					if k != inner {
						at[g.meta.Dimensions[i].ID] = members[k][pos[k]].Key
					}
				}
			}
			for start := 0; start < len(metrics); start += 5 {
				batch := metrics[start:min(start+5, len(metrics))]
				out, err := read(g.meta.Dimensions[dimAt[inner]].ID, at, batch)
				if err != nil {
					return nil, err
				}
				if len(grouped) == 1 {
					if n := len(kept(0, out.Categories)); n > maxGroupMembers {
						return nil, invalid("%s has %d members here; filter it or set leaves_only", names[0], n)
					}
				}
				for ci, c := range out.Categories {
					if under[inner] != nil && !under[inner][c.Key] {
						continue
					}
					codes, labels := make([]string, len(grouped)), make([]string, len(grouped))
					for k := range grouped {
						if k == inner {
							codes[k], labels[k] = c.Key, c.Label
						} else {
							codes[k], labels[k] = members[k][pos[k]].Key, members[k][pos[k]].Label
						}
					}
					key := strings.Join(codes, "\x1f")
					row, seen := rows[key]
					if !seen {
						row = Row{}
						for k := range grouped {
							codeKey, labelKey := memberKeys(k)
							row[codeKey], row[labelKey] = codes[k], labels[k]
						}
						rows[key] = row
						order = append(order, key)
					}
					for _, sr := range out.Series {
						v := Value{State: "absent"}
						meta := metrics[slices.IndexFunc(metrics, func(m metricCol) bool { return m.ref.ID == sr.MetricID })].meta
						switch {
						case meta.Format == "text":
							// Words have no series: read them filtered to one member of every dimension.
						case ci < len(sr.Values) && sr.Values[ci] != nil && meta.Format == "picklist":
							if pv, ok := meta.picked(*sr.Values[ci]); ok {
								v = pv
							}
						case ci < len(sr.Values) && sr.Values[ci] != nil:
							v = meta.shown(*sr.Values[ci])
						}
						row[sr.MetricID] = v
					}
				}
			}
			if len(grouped) == 1 {
				break
			}
			// The next combination of the outer dimensions' members.
			k := len(grouped) - 1
			for ; k >= 0; k-- {
				if k == inner {
					continue
				}
				if pos[k]++; pos[k] < len(members[k]) {
					break
				}
				pos[k] = 0
			}
			if k < 0 {
				break
			}
		}
		if len(grouped) > 1 {
			// Rows in the order asked for: by each dimension's members in turn.
			rank := make([]map[string]int, len(grouped))
			for k := range grouped {
				rank[k] = map[string]int{}
				for n, c := range members[k] {
					rank[k][c.Key] = n
				}
			}
			slices.SortStableFunc(order, func(a, b string) int {
				ca, cb := strings.Split(a, "\x1f"), strings.Split(b, "\x1f")
				for k := range grouped {
					if ra, rb := rank[k][ca[k]], rank[k][cb[k]]; ra != rb {
						if ra < rb {
							return -1
						}
						return 1
					}
				}
				return 0
			})
			var parts []string
			for k := range grouped {
				codeKey, labelKey := memberKeys(k)
				parts = append(parts, fmt.Sprintf("%s and %s for %s", codeKey, labelKey, names[k]))
			}
			res.Notes = append(res.Notes, "each row is one combination: "+strings.Join(parts, "; "))
		}
		for _, key := range order {
			res.Rows = append(res.Rows, rows[key])
		}
		res.Notes = append(res.Notes, "\"absent\" values have no number for you: nothing recorded or calculable there, or the value depends on data hidden from you. They are not zero.")
		if !q.LeavesOnly {
			res.Notes = append(res.Notes, "rows include parent members beside their children; do not add parents and children together — set leaves_only to read leaf members only")
		}
	}
	res.ReadAt = s.s.now().UTC().Format(time.RFC3339)
	res.Returned = len(res.Rows)
	res.Complete = true
	return res, nil
}

func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}
