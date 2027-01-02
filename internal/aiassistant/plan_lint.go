package aiassistant

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/formula"
)

// LintProposalStep holds a plan step to what the dry run cannot see: a step
// that would save cleanly and compute the wrong thing. The AI Developer's
// plans passed the dry run with six P&L lines written as the formula "0",
// margins and variance percentages totalled by average, and monthly
// planning rates added up into a year (6.04% a month read 72.48%). These are
// refusals for the assistant only — a developer in the console can still
// save any of them on purpose.
func LintProposalStep(tool string, params json.RawMessage) error {
	if err := unknownParams(tool, params); err != nil {
		return err
	}
	if tool != "create_metric" && tool != "update_metric" {
		return nil
	}
	var p struct {
		Name        string  `json:"name"`
		Formula     string  `json:"formula"`
		IsInput     *bool   `json:"is_input"`
		AggRule     *string `json:"agg_rule"`
		Format      string  `json:"format"`
		TimeSummary *string `json:"time_summary"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p.Formula), "="))
	calculated := text != "" && (p.IsInput == nil || !*p.IsInput)
	// A percentage input needs both totals set; the two used to be refused
	// one at a time, and gpt-5-mini fixed one, then the other, then the first
	// again for four turns (2026-11-11) — one message names every field.
	inputSummed := tool == "create_metric" && p.IsInput != nil && *p.IsInput && p.Format == "percentage" &&
		(p.AggRule == nil || *p.AggRule == "" || *p.AggRule == "sum")
	timeSummed := tool == "create_metric" && p.Format == "percentage" && percentSummedOverTime(p.IsInput != nil && *p.IsInput, p.AggRule, p.TimeSummary)
	switch {
	case inputSummed && timeSummed:
		return fmt.Errorf("metric %q is a percentage input totalled by sum, over its dimensions and over time: a region or a year would show the percentages added up "+
			"(6%% a month reads 72%% for the year). Set BOTH fields in this step: agg_rule \"average\" and time_summary \"average\" "+
			"(or time_summary \"last\" or \"none\" when that is what the source shows)", p.Name)
	case inputSummed:
		return fmt.Errorf("metric %q is a percentage input totalled by sum: a year or a region would show the percentages added up. "+
			"Use agg_rule \"average\" (an input has no formula to re-evaluate); keep its time_summary as it is", p.Name)
	case timeSummed:
		return fmt.Errorf("metric %q is a percentage totalled over time by sum (the default): a year would show its months' percentages added up "+
			"(6%% a month reads 72%%). Use time_summary \"average\" — a year is its months' sum / 12 — or \"last\" or \"none\" when that is what the source shows; keep its agg_rule as it is", p.Name)
	}
	if !calculated {
		return nil
	}
	node, parseErr := formula.Parse(text)
	if parseErr == nil {
		if call := singleMetricAggregate(node); call != "" {
			return fmt.Errorf("metric %q: %s of a single metric is that metric itself — a formula is evaluated at each cell, not over the model. "+
				"A total over a dimension is a metric on a grid without that dimension (it reads the other metric's total), "+
				"or LOOKUP(metric, dimension, \"<a parent member>\"); a total by a property is SUMIFS(source, {Dimension}.property, \"value\")",
				p.Name, call)
		}
	}
	if parseErr == nil && literalOnly(node) {
		return placeholderFormulaError{fmt.Sprintf("metric %q: the formula %q reads nothing, so every cell is that constant — a placeholder, not a calculation. "+
			"Write the real formula (a total of other metrics by a property is SUMIFS(source, {Dimension}.property, \"value\")), "+
			"or ask the developer how this line is computed", p.Name, p.Formula)}
	}
	if tool != "create_metric" || p.Format != "percentage" {
		return nil
	}
	agg := ""
	if p.AggRule != nil {
		agg = *p.AggRule
	}
	if agg == "" || agg == "sum" || agg == "average" {
		shown := agg
		if shown == "" {
			shown = "sum (the default)"
		}
		return fmt.Errorf("metric %q is a calculated percentage with agg_rule %s: its total would add or average the members' percentages. "+
			"Use agg_rule \"formula\" so a total is the formula on the totals (total margin / total revenue)", p.Name, shown)
	}
	if strings.Contains(text, "/") && !strings.Contains(text, "100") {
		return fmt.Errorf("metric %q: a Percentage metric stores percent units (68 shows as 68%%), but %q is a fraction (0.68 would show as 0.68%%). "+
			"Multiply the ratio by 100", p.Name, p.Formula)
	}
	return nil
}

// percentSummedOverTime reports a percentage whose year is its periods'
// percentages added up: time_summary left out or "sum" on an input, or on a
// calculation with agg_rule "none" (formula and rate re-evaluate the formula
// at an aggregate period; sum and average are refused on their own).
func percentSummedOverTime(input bool, aggRule, timeSummary *string) bool {
	if timeSummary != nil && *timeSummary != "" && *timeSummary != "sum" {
		return false
	}
	agg := ""
	if aggRule != nil {
		agg = *aggRule
	}
	return input || agg == "none"
}

// literalOnly reports a formula with no name and no function call in it:
// numbers, text and arithmetic on them only.
func literalOnly(n formula.Node) bool {
	switch v := n.(type) {
	case *formula.NumberLit, *formula.StringLit, *formula.BoolLit:
		return true
	case *formula.UnaryExpr:
		return literalOnly(v.Expr)
	case *formula.BinaryExpr:
		return literalOnly(v.Left) && literalOnly(v.Right)
	}
	return false
}

// singleMetricAggregate finds SUM(x), AVERAGE(x), MIN(x), MAX(x) or COUNT(x)
// over one bare name — the assistant wrote SUM(rolling_revenue_forecast)
// for a model-wide total — and returns how it was written, or "".
func singleMetricAggregate(n formula.Node) string {
	switch v := n.(type) {
	case *formula.CallExpr:
		switch strings.ToUpper(v.Name) {
		case "SUM", "AVERAGE", "MIN", "MAX", "COUNT":
			if len(v.Args) == 1 {
				if id, ok := v.Args[0].(*formula.Ident); ok {
					return fmt.Sprintf("%s(%s)", strings.ToUpper(v.Name), id.Name)
				}
			}
		}
		for _, a := range v.Args {
			if s := singleMetricAggregate(a); s != "" {
				return s
			}
		}
	case *formula.BinaryExpr:
		if s := singleMetricAggregate(v.Left); s != "" {
			return s
		}
		return singleMetricAggregate(v.Right)
	case *formula.UnaryExpr:
		return singleMetricAggregate(v.Expr)
	}
	return ""
}

// PercentUnitsMisuse finds "1 + p" or "1 - p" where p is named in
// percentMetrics (the revision's Percentage metrics, stored in percent units
// — 5.6 for 5.6%), and returns p, or "". Live, the assistant wrote
// prior_year_revenue * (1 + revenue_planning_pct) over values such as 5.6.
func PercentUnitsMisuse(text string, percentMetrics map[string]bool) string {
	node, err := formula.Parse(strings.TrimPrefix(strings.TrimSpace(text), "="))
	if err != nil {
		return ""
	}
	var walk func(n formula.Node) string
	walk = func(n formula.Node) string {
		switch v := n.(type) {
		case *formula.BinaryExpr:
			if v.Op == "+" || v.Op == "-" {
				for _, pair := range [][2]formula.Node{{v.Left, v.Right}, {v.Right, v.Left}} {
					if num, ok := pair[0].(*formula.NumberLit); ok && num.Val == 1 {
						if id, ok := pair[1].(*formula.Ident); ok && percentMetrics[strings.ToLower(id.Name)] {
							return id.Name
						}
					}
				}
			}
			if s := walk(v.Left); s != "" {
				return s
			}
			return walk(v.Right)
		case *formula.UnaryExpr:
			return walk(v.Expr)
		case *formula.CallExpr:
			for _, a := range v.Args {
				if s := walk(a); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(node)
}

// knownParams lists what the most used write tools read. A key outside it
// was dropped without a word: create_grid's "metrics" left every grid the
// assistant built empty, and create_metric's "value": 9 left a setting blank.
var knownParams = map[string][]string{
	"create_metric": {"name", "label", "formula", "is_input", "format", "format_decimals", "format_currency", "agg_rule", "revision_id",
		"agg_numerator_metric_id", "agg_denominator_metric_id", "time_summary", "tags", "picklist_dimension", "picklist_allow_parents", "highlight_rules", "closed_when", "input_rules", "dimension_rules", "approval_watch", "blank_as_zero"},
	"create_grid": {"name", "revision_id", "metric_ids", "dimension_ids", "metrics", "dimensions", "tags", "members"},
}

func unknownParams(tool string, params json.RawMessage) error {
	known, ok := knownParams[tool]
	if !ok {
		return nil
	}
	var p map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	set := map[string]bool{}
	for _, k := range known {
		set[k] = true
	}
	var unknown []string
	for k := range p {
		if !set[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	if tool == "create_metric" && (p["value"] != nil || p["initial_value"] != nil || p["default_value"] != nil) {
		return fmt.Errorf("create_metric has no value: an input's values are typed by people in a grid or imported (import_file_data) — "+
			"leave it out and tell the developer which value to enter (it reads: %s)", strings.Join(known, ", "))
	}
	return fmt.Errorf("%s does not read %s — it reads: %s", tool, strings.Join(unknown, ", "), strings.Join(known, ", "))
}

// PercentFactorMisuse finds a product in text that multiplies a Percentage
// metric (stored in percent units — 6 for 6%) without dividing by 100, and
// returns that metric, or "". Each percentage factor counts +1, a × 100
// +1, a ÷ 100 (or × 0.01) −1 and a percentage divisor −1; a product whose
// count is above what its result holds — 1 for a Percentage result, else 0 —
// is a misuse: target = base × growth_pct is 100 times too large. Live, the
// assistant wrote ly_sales × growth_pct over values such as 6.
func PercentFactorMisuse(text string, percentMetrics map[string]bool, resultIsPercent bool) string {
	node, err := formula.Parse(strings.TrimPrefix(strings.TrimSpace(text), "="))
	if err != nil {
		return ""
	}
	want := 0
	if resultIsPercent {
		want = 1
	}
	isChain := func(n formula.Node) bool {
		b, ok := n.(*formula.BinaryExpr)
		return ok && (b.Op == "*" || b.Op == "/")
	}
	// count walks one chain of × and ÷; others collects what lies beyond it.
	var count func(n formula.Node, num bool, pct *[]string, power *int, others *[]formula.Node)
	count = func(n formula.Node, num bool, pct *[]string, power *int, others *[]formula.Node) {
		sign := 1
		if !num {
			sign = -1
		}
		switch v := n.(type) {
		case *formula.BinaryExpr:
			if v.Op == "*" {
				count(v.Left, num, pct, power, others)
				count(v.Right, num, pct, power, others)
				return
			}
			if v.Op == "/" {
				count(v.Left, num, pct, power, others)
				count(v.Right, !num, pct, power, others)
				return
			}
			*others = append(*others, v)
		case *formula.NumberLit:
			switch v.Val {
			case 100:
				*power += sign
			case 0.01:
				*power -= sign
			}
		case *formula.Ident:
			if percentMetrics[strings.ToLower(v.Name)] {
				*power += sign
				if num {
					*pct = append(*pct, v.Name)
				}
			}
		default:
			*others = append(*others, v)
		}
	}
	var walk func(n formula.Node) string
	walk = func(n formula.Node) string {
		if isChain(n) {
			var pct []string
			var others []formula.Node
			power := 0
			count(n, true, &pct, &power, &others)
			if len(pct) > 0 && power > want {
				return pct[0]
			}
			for _, o := range others {
				if s := walk(o); s != "" {
					return s
				}
			}
			return ""
		}
		switch v := n.(type) {
		case *formula.BinaryExpr:
			if s := walk(v.Left); s != "" {
				return s
			}
			return walk(v.Right)
		case *formula.UnaryExpr:
			return walk(v.Expr)
		case *formula.CallExpr:
			for _, a := range v.Args {
				if s := walk(a); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(node)
}

// SelfCriteriaSum is a conditional aggregation whose every criterion is a
// dimension compared with itself — SUMIFS(src, Region, Region): it keeps
// the cell's own member of every dimension, so on a cell carrying all of the
// source's dimensions it is just the cell's own value.
type SelfCriteriaSum struct {
	Call   string   // the function, as written
	Source string   // the summed metric
	Dims   []string // the dimensions compared with themselves
}

// SelfCriteriaSums finds them in text. Live, the assistant divided by
// SUMIFS(weighted_base_product, Region, Region) for the region's total and
// every product's share came out 100%; the total is LOOKUP over the other
// dimension's total member.
func SelfCriteriaSums(text string) []SelfCriteriaSum {
	node, err := formula.Parse(strings.TrimPrefix(strings.TrimSpace(text), "="))
	if err != nil {
		return nil
	}
	var out []SelfCriteriaSum
	var walk func(n formula.Node)
	walk = func(n formula.Node) {
		switch v := n.(type) {
		case *formula.BinaryExpr:
			walk(v.Left)
			walk(v.Right)
		case *formula.UnaryExpr:
			walk(v.Expr)
		case *formula.CallExpr:
			for _, a := range v.Args {
				walk(a)
			}
			var source formula.Node
			var pairs []formula.Node
			switch strings.ToUpper(v.Name) {
			case "SUMIFS", "AVERAGEIFS", "MINIFS", "MAXIFS", "STDEVIFS", "VARIFS":
				if len(v.Args) >= 3 && len(v.Args)%2 == 1 {
					source, pairs = v.Args[0], v.Args[1:]
				}
			case "SUMIF", "AVERAGEIF":
				if len(v.Args) == 3 {
					source, pairs = v.Args[2], v.Args[:2]
				}
			}
			src, ok := source.(*formula.Ident)
			if !ok {
				return
			}
			var dims []string
			for i := 0; i+1 < len(pairs); i += 2 {
				r, rok := pairs[i].(*formula.Ident)
				c, cok := pairs[i+1].(*formula.Ident)
				if !rok || !cok || !strings.EqualFold(r.Name, c.Name) {
					return
				}
				dims = append(dims, r.Name)
			}
			if len(dims) > 0 {
				out = append(out, SelfCriteriaSum{Call: v.Name, Source: src.Name, Dims: dims})
			}
		}
	}
	walk(node)
	return out
}

// placeholderFormulaError is LintProposalStep refusing a formula that reads
// nothing.
type placeholderFormulaError struct{ msg string }

func (e placeholderFormulaError) Error() string { return e.msg }

// FilledLater reports, by step index, the create_metric steps whose metric
// a later update_metric of the same plan gives a formula that reads
// something: their constant formula is a placeholder the plan replaces —
// how OrderByDependencies creates a carried-forward pair — not one left in
// the model, so LintProposalStep's refusal of it does not apply.
func FilledLater(steps []ProposalStep) map[int]bool {
	out := map[int]bool{}
	for i, s := range steps {
		if s.Tool != "create_metric" {
			continue
		}
		var c struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(s.Params, &c) != nil || c.Name == "" {
			continue
		}
		for _, later := range steps[i+1:] {
			var u struct {
				MetricID string `json:"metric_id"`
				Formula  string `json:"formula"`
			}
			if later.Tool != "update_metric" || json.Unmarshal(later.Params, &u) != nil || !strings.EqualFold(strings.TrimSpace(u.MetricID), strings.TrimSpace(c.Name)) {
				continue
			}
			if node, err := formula.Parse(strings.TrimPrefix(strings.TrimSpace(u.Formula), "=")); err == nil && !literalOnly(node) {
				out[i] = true
			}
		}
	}
	return out
}

// IsPlaceholderFormula reports whether err is LintProposalStep refusing a
// formula that reads nothing.
func IsPlaceholderFormula(err error) bool {
	var p placeholderFormulaError
	return errors.As(err, &p)
}
