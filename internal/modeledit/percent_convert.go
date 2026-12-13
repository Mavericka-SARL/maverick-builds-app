package modeledit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/formula"
)

// PercentConversion is what moving a model from percent units (25 is 25%)
// to fractions (0.25 is 25%; migration 208, owner decision 2026-12-13)
// changes, or would: the typed values of its percentage inputs divided by
// 100, the formulas it can rewrite and prove unchanged in meaning, the rule
// thresholds on percentages, and what it leaves for the developer to review
// — a blanket rewrite would get thresholds and "/ 100" wrong silently (one
// FP&A database: 184 formulas reading a percentage).
type PercentConversion struct {
	Values   []PercentValues `json:"values"`
	Formulas []FormulaChange `json:"formulas"`
	Rules    []RuleChange    `json:"rules"`
	Review   []ReviewItem    `json:"review"`
}

// PercentValues is a percentage input's typed cells in one revision.
type PercentValues struct {
	Metric   string `json:"metric"`
	Revision string `json:"revision"`
	Cells    int    `json:"cells"`
}

// FormulaChange is a formula rewritten for fractions.
type FormulaChange struct {
	Metric   string `json:"metric"`
	Revision string `json:"revision"`
	Before   string `json:"before"`
	After    string `json:"after"`
}

// RuleChange is a metric's rule thresholds divided by 100: its accepted
// values, highlights or closed cells.
type RuleChange struct {
	Metric   string `json:"metric"`
	Revision string `json:"revision"`
	Rule     string `json:"rule"` // input_rules, highlight_rules, closed_when
}

// ReviewItem is what the conversion leaves as it is, for the developer to
// check: a formula reading a percentage in a way it cannot prove, a
// percentage formula it cannot place, records posting into a percentage, a
// line a member formats as a percentage.
type ReviewItem struct {
	Metric   string `json:"metric,omitempty"`
	Revision string `json:"revision,omitempty"`
	Formula  string `json:"formula,omitempty"`
	Reason   string `json:"reason"`
}

// ErrAlreadyFractions: the model holds fractions already.
var ErrAlreadyFractions = errors.New("the model holds percentages as fractions already")

type convMetric struct {
	id, revID, revName, name, format, formula string
	isInput                                   bool
	inputRules, highlights, closed            []byte
}

// PlanPercentConversion works out what ConvertPercentsToFractions would do
// to modelID, changing nothing.
func PlanPercentConversion(ctx context.Context, db DB, modelID string) (*PercentConversion, error) {
	plan, _, err := planPercentConversion(ctx, db, modelID)
	return plan, err
}

// ConvertPercentsToFractions moves modelID to fractions inside the caller's
// transaction, as PlanPercentConversion says, and answers that plan; the
// caller recalculates the model's revisions afterwards. Items for review are
// left as they are.
func ConvertPercentsToFractions(ctx context.Context, db DB, modelID string) (*PercentConversion, error) {
	plan, work, err := planPercentConversion(ctx, db, modelID)
	if err != nil {
		return nil, err
	}
	// Carried, not entered: the metrics' input rules do not refuse them.
	if _, err := db.Exec(ctx, `SELECT set_config('mvx.skip_input_rules', 'on', true)`); err != nil {
		return nil, err
	}
	if len(work.inputs) > 0 {
		if _, err := db.Exec(ctx, `UPDATE runtime.fact_input SET value = value / 100
			WHERE metric_id = ANY($1::uuid[]) AND source_ref IS NULL`, work.inputs); err != nil {
			return nil, fmt.Errorf("convert values: %w", err)
		}
	}
	if _, err := db.Exec(ctx, `SELECT set_config('mvx.skip_input_rules', '', true)`); err != nil {
		return nil, err
	}
	for id, f := range work.formulas {
		if _, err := db.Exec(ctx, `UPDATE model.metric_def SET formula = $2 WHERE id = $1::uuid`, id, f); err != nil {
			return nil, fmt.Errorf("rewrite a formula: %w", err)
		}
	}
	for id, r := range work.rules {
		if _, err := db.Exec(ctx, `UPDATE model.metric_def SET input_rules = COALESCE($2::jsonb, input_rules),
			highlight_rules = COALESCE($3::jsonb, highlight_rules), closed_when = COALESCE($4::jsonb, closed_when) WHERE id = $1::uuid`,
			id, r.inputRules, r.highlights, r.closed); err != nil {
			return nil, fmt.Errorf("convert rule thresholds: %w", err)
		}
	}
	if _, err := db.Exec(ctx, `UPDATE core.model SET percent_mode = $2, updated_at = now() WHERE id = $1::uuid`, modelID, PercentFractions); err != nil {
		return nil, fmt.Errorf("set the model's percent mode: %w", err)
	}
	return plan, nil
}

type ruleUpdate struct{ inputRules, highlights, closed []byte }

type convWork struct {
	inputs   []string
	formulas map[string]string
	rules    map[string]ruleUpdate
}

func planPercentConversion(ctx context.Context, db DB, modelID string) (*PercentConversion, *convWork, error) {
	var mode string
	if err := db.QueryRow(ctx, `SELECT percent_mode FROM core.model WHERE id = $1::uuid`, modelID).Scan(&mode); err != nil {
		return nil, nil, fmt.Errorf("model not found: %w", err)
	}
	if mode == PercentFractions {
		return nil, nil, ErrAlreadyFractions
	}
	rows, err := db.Query(ctx, `
		SELECT md.id::text, COALESCE(md.revision_id::text, ''), COALESCE(r.name, ''), md.name, COALESCE(md.format, ''),
		       COALESCE(md.formula, ''), md.is_input, COALESCE(md.input_rules, 'null'::jsonb), COALESCE(md.highlight_rules, '[]'::jsonb),
		       COALESCE(md.closed_when, '[]'::jsonb)
		FROM model.metric_def md LEFT JOIN model.revision r ON r.id = md.revision_id
		WHERE md.model_id = $1::uuid
		ORDER BY r.name, md.name`, modelID)
	if err != nil {
		return nil, nil, err
	}
	var metrics []convMetric
	for rows.Next() {
		var m convMetric
		if err := rows.Scan(&m.id, &m.revID, &m.revName, &m.name, &m.format, &m.formula, &m.isInput, &m.inputRules, &m.highlights, &m.closed); err != nil {
			rows.Close()
			return nil, nil, err
		}
		metrics = append(metrics, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// The percentage metrics of each revision, by lower-cased name.
	pct := map[string]map[string]bool{}
	for _, m := range metrics {
		if m.format == "percentage" {
			if pct[m.revID] == nil {
				pct[m.revID] = map[string]bool{}
			}
			pct[m.revID][strings.ToLower(m.name)] = true
		}
	}
	plan := &PercentConversion{Values: []PercentValues{}, Formulas: []FormulaChange{}, Rules: []RuleChange{}, Review: []ReviewItem{}}
	work := &convWork{formulas: map[string]string{}, rules: map[string]ruleUpdate{}}
	for _, m := range metrics {
		names := pct[m.revID]
		if m.isInput && m.format == "percentage" {
			var typed, posted int
			if err := db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE source_ref IS NULL), count(*) FILTER (WHERE source_ref IS NOT NULL)
				FROM runtime.fact_input WHERE metric_id = $1::uuid`, m.id).Scan(&typed, &posted); err != nil {
				return nil, nil, err
			}
			work.inputs = append(work.inputs, m.id)
			if typed > 0 {
				plan.Values = append(plan.Values, PercentValues{Metric: m.name, Revision: m.revName, Cells: typed})
			}
			if posted > 0 {
				plan.Review = append(plan.Review, ReviewItem{Metric: m.name, Revision: m.revName,
					Reason: fmt.Sprintf("records post %d value(s) into it as their field holds them (25 for 25%%): change the field to fractions, or the posting, then sync the table", posted)})
			}
		}
		if !m.isInput && strings.TrimSpace(m.formula) != "" {
			after, ok, reason := convertFormula(m.formula, m.format == "percentage", names)
			switch {
			case !ok:
				plan.Review = append(plan.Review, ReviewItem{Metric: m.name, Revision: m.revName, Formula: m.formula, Reason: reason})
			case after != m.formula:
				plan.Formulas = append(plan.Formulas, FormulaChange{Metric: m.name, Revision: m.revName, Before: m.formula, After: after})
				work.formulas[m.id] = after
			}
		}
		upd, changed, err := convertRules(m, names)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range changed {
			plan.Rules = append(plan.Rules, RuleChange{Metric: m.name, Revision: m.revName, Rule: r})
		}
		if len(changed) > 0 {
			work.rules[m.id] = upd
		}
	}
	// Lines a member formats as a percentage hold numbers of whatever metric
	// is shown on them: which are percents cannot be told from here.
	drows, err := db.Query(ctx, `SELECT d.name, d.format_property, COALESCE(r.name, '') FROM model.dimension_def d
		LEFT JOIN model.revision r ON r.id = d.revision_id WHERE d.model_id = $1::uuid AND d.format_property <> '' ORDER BY r.name, d.name`, modelID)
	if err != nil {
		return nil, nil, err
	}
	for drows.Next() {
		var dim, prop, rev string
		if err := drows.Scan(&dim, &prop, &rev); err != nil {
			drows.Close()
			return nil, nil, err
		}
		plan.Review = append(plan.Review, ReviewItem{Revision: rev,
			Reason: fmt.Sprintf("%s formats its members' cells by their %s: the values and formulas of its percentage lines are not converted — check them", dim, prop)})
	}
	drows.Close()
	return plan, work, drows.Err()
}

// convertFormula rewrites text for fractions: a percentage built as
// "… * 100" loses the "* 100", and "p / 100" of a percentage metric p
// becomes p. Each rewrite is proven by parsing: the new formula's tree must
// be the old one's with exactly that change. ok is false, with why, for a
// formula reading a percentage any other way, and for a percentage formula
// whose scale it cannot tell; such a formula is left as it is.
func convertFormula(text string, isPct bool, pctNames map[string]bool) (after string, ok bool, reason string) {
	node, err := formula.Parse(text)
	if err != nil {
		return text, false, "it does not parse"
	}
	want := node
	after = text
	stripped := false
	if isPct {
		if inner, found := timesHundred(node); found {
			if t, ok2 := stripTimesHundredText(after); ok2 && sameTree(t, inner) {
				after, want, stripped = t, inner, true
			}
		}
	}
	if len(pctNames) > 0 {
		next := divHundredRemoved(want, pctNames)
		if !reflect.DeepEqual(next, want) {
			t := after
			for name := range pctNames {
				t = divHundredPattern(name).ReplaceAllString(t, "${1}")
			}
			if !sameTree(t, next) {
				return text, false, "it reads a percentage divided by 100 in a way the conversion cannot rewrite safely"
			}
			after, want = t, next
		}
	}
	// What still reads a percentage outside a "/ 100" now gone.
	refs := pctRefs(stripDiv(node, isPct && stripped, pctNames), pctNames)
	switch {
	case isPct && stripped && len(refs) == 0:
		return after, true, "" // a ratio of amounts, now a fraction
	case isPct && !stripped && scaleFree(want, pctNames):
		return after, true, "" // percentages added, subtracted or copied: they scale with their sources
	case isPct:
		return text, false, "a percentage whose formula the conversion cannot place on the new scale (no \"* 100\" at its end): check it gives 0.25 for 25%"
	case len(refs) == 0:
		return after, true, "" // reads no percentage (or only the "/ 100" rewritten)
	}
	return text, false, fmt.Sprintf("it reads %s, now a fraction: check its numbers (a threshold of 20 is now 0.2; \"/ 100\" goes)", strings.Join(refs, ", "))
}

var stripTimesRE = regexp.MustCompile(`^(\s*=?)([\s\S]*?)\s*\*\s*100(?:\.0+)?\s*$`)
var stripTimesLeadRE = regexp.MustCompile(`^(\s*=?)\s*100(?:\.0+)?\s*\*\s*([\s\S]*?)\s*$`)

func stripTimesHundredText(text string) (string, bool) {
	if m := stripTimesRE.FindStringSubmatch(text); m != nil {
		return m[1] + m[2], true
	}
	if m := stripTimesLeadRE.FindStringSubmatch(text); m != nil {
		return m[1] + m[2], true
	}
	return "", false
}

func divHundredPattern(name string) *regexp.Regexp {
	q := regexp.QuoteMeta(name)
	return regexp.MustCompile(`(?i)((?:\{` + q + `\}|\b` + q + `\b))\s*/\s*100(?:\.0+)?\b`)
}

// timesHundred is n's operand when n is x * 100 or 100 * x.
func timesHundred(n formula.Node) (formula.Node, bool) {
	b, ok := n.(*formula.BinaryExpr)
	if !ok || b.Op != "*" {
		return nil, false
	}
	if isHundred(b.Right) {
		return b.Left, true
	}
	if isHundred(b.Left) {
		return b.Right, true
	}
	return nil, false
}

func isHundred(n formula.Node) bool {
	l, ok := n.(*formula.NumberLit)
	return ok && l.Val == 100
}

func isPctRef(n formula.Node, pctNames map[string]bool) bool {
	id, ok := n.(*formula.Ident)
	return ok && pctNames[strings.ToLower(id.Name)]
}

// divHundredRemoved is n with every p / 100 of a percentage metric p
// replaced by p, and every (x * p) / 100 by x * p — a percentage applied
// to an amount.
func divHundredRemoved(n formula.Node, pctNames map[string]bool) formula.Node {
	switch x := n.(type) {
	case *formula.BinaryExpr:
		if x.Op == "/" && isHundred(x.Right) {
			if isPctRef(x.Left, pctNames) {
				return x.Left
			}
			if p, ok := x.Left.(*formula.BinaryExpr); ok && p.Op == "*" && (isPctRef(p.Left, pctNames) || isPctRef(p.Right, pctNames)) {
				return &formula.BinaryExpr{Op: "*", Left: divHundredRemoved(p.Left, pctNames), Right: divHundredRemoved(p.Right, pctNames)}
			}
		}
		return &formula.BinaryExpr{Op: x.Op, Left: divHundredRemoved(x.Left, pctNames), Right: divHundredRemoved(x.Right, pctNames)}
	case *formula.UnaryExpr:
		return &formula.UnaryExpr{Op: x.Op, Expr: divHundredRemoved(x.Expr, pctNames)}
	case *formula.CallExpr:
		args := make([]formula.Node, len(x.Args))
		for i, a := range x.Args {
			args[i] = divHundredRemoved(a, pctNames)
		}
		c := *x
		c.Args = args
		return &c
	}
	return n
}

// stripDiv is n without the percentages a removable "/ 100" applies to
// (divHundredRemoved's two shapes), replaced by a 0 — what pctRefs then finds
// still reads a percentage some other way. outerTimes drops n's own
// "* 100" first.
func stripDiv(n formula.Node, outerTimes bool, pctNames map[string]bool) formula.Node {
	if outerTimes {
		if inner, ok := timesHundred(n); ok {
			n = inner
		}
	}
	var walk func(formula.Node) formula.Node
	walk = func(n formula.Node) formula.Node {
		switch x := n.(type) {
		case *formula.BinaryExpr:
			if x.Op == "/" && isHundred(x.Right) {
				if isPctRef(x.Left, pctNames) {
					return &formula.NumberLit{}
				}
				if p, ok := x.Left.(*formula.BinaryExpr); ok && p.Op == "*" {
					if isPctRef(p.Left, pctNames) {
						return walk(p.Right)
					}
					if isPctRef(p.Right, pctNames) {
						return walk(p.Left)
					}
				}
			}
			return &formula.BinaryExpr{Op: x.Op, Left: walk(x.Left), Right: walk(x.Right)}
		case *formula.UnaryExpr:
			return &formula.UnaryExpr{Op: x.Op, Expr: walk(x.Expr)}
		case *formula.CallExpr:
			args := make([]formula.Node, len(x.Args))
			for i, a := range x.Args {
				args[i] = walk(a)
			}
			c := *x
			c.Args = args
			return &c
		}
		return n
	}
	return walk(n)
}

// pctRefs are the percentage metrics n reads, as written, sorted.
func pctRefs(n formula.Node, pctNames map[string]bool) []string {
	seen := map[string]bool{}
	var walk func(formula.Node)
	walk = func(n formula.Node) {
		switch x := n.(type) {
		case *formula.Ident:
			if pctNames[strings.ToLower(x.Name)] {
				seen[x.Name] = true
			}
		case *formula.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *formula.UnaryExpr:
			walk(x.Expr)
		case *formula.CallExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(n)
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// scaleFree reports whether n is percentages copied, negated, added or
// subtracted — a value that scales with them.
func scaleFree(n formula.Node, pctNames map[string]bool) bool {
	switch x := n.(type) {
	case *formula.Ident:
		return pctNames[strings.ToLower(x.Name)]
	case *formula.UnaryExpr:
		return x.Op == "-" && scaleFree(x.Expr, pctNames)
	case *formula.BinaryExpr:
		return (x.Op == "+" || x.Op == "-") && scaleFree(x.Left, pctNames) && scaleFree(x.Right, pctNames)
	}
	return false
}

func sameTree(text string, want formula.Node) bool {
	got, err := formula.Parse(text)
	return err == nil && reflect.DeepEqual(got, want)
}

// convertRules divides by 100 the thresholds m's rules hold on a percentage:
// its accepted values (a percentage input), its highlights testing a
// percentage, its closed rules reading one. It answers the new rule JSON
// (nil for unchanged) and which rules changed.
func convertRules(m convMetric, pctNames map[string]bool) (ruleUpdate, []string, error) {
	var upd ruleUpdate
	var changed []string
	if m.isInput && m.format == "percentage" && len(m.inputRules) > 0 && string(m.inputRules) != "null" {
		var r map[string]any
		if json.Unmarshal(m.inputRules, &r) == nil {
			touched := false
			for _, k := range []string{"min", "max"} {
				if v, ok := r[k].(float64); ok {
					r[k] = v / 100
					touched = true
				}
			}
			if touched {
				upd.inputRules, _ = json.Marshal(r)
				changed = append(changed, "input_rules")
			}
		}
	}
	var hl []map[string]any
	if json.Unmarshal(m.highlights, &hl) == nil {
		touched := false
		for _, r := range hl {
			tested := m.format == "percentage"
			if name, ok := r["metric"].(string); ok && name != "" {
				tested = pctNames[strings.ToLower(name)]
			}
			if !tested {
				continue
			}
			for _, k := range []string{"value", "value2"} {
				if v, ok := r[k].(float64); ok {
					r[k] = v / 100
					touched = true
				}
			}
		}
		if touched {
			upd.highlights, _ = json.Marshal(hl)
			changed = append(changed, "highlight_rules")
		}
	}
	var cl []map[string]any
	if json.Unmarshal(m.closed, &cl) == nil {
		touched := false
		for _, r := range cl {
			if name, ok := r["metric"].(string); !ok || !pctNames[strings.ToLower(name)] {
				continue
			}
			if v, ok := r["value"].(float64); ok {
				r["value"] = v / 100
				touched = true
			}
		}
		if touched {
			upd.closed, _ = json.Marshal(cl)
			changed = append(changed, "closed_when")
		}
	}
	return upd, changed, nil
}
