package gateway

import (
	"fmt"
	"strconv"

	"github.com/mavericks-engine/mavericks/internal/reporting"
)

// The AI Advisor's grid reads as a table (owner, 2027-01-01: cut the AI's
// tokens). A reporting result names the metric's id and {"state","value"}
// in every row, and a member's label and code even where they are the same:
// a 300-row read was about 75 KB, and every later AI call of the turn sends
// it again. The table names each column once; each row is its members,
// then one value per metric. Nothing is left out: the figures check reads
// the numbers from it as from the full result.

// compactValue is a value in a table: its number, its text, or where it
// has none, {"state": …} (never 0).
func compactValue(v any) any {
	val, ok := v.(reporting.Value)
	if !ok {
		if p, isPtr := v.(*reporting.Value); isPtr && p != nil {
			val, ok = *p, true
		}
	}
	if !ok {
		return v
	}
	switch {
	case val.State == "ok" && val.Value != nil:
		return roundSig(*val.Value)
	case val.State == "ok" && val.Text != nil:
		return *val.Text
	case val.State == "ok":
		return nil
	}
	return map[string]string{"state": val.State}
}

// roundSig is v to 10 significant digits: a value the engine computed to
// 463.302109054849 keeps every digit a person reads, in fewer characters.
func roundSig(v float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 10, 64), 64)
	if err != nil {
		return v
	}
	return r
}

// memberColumns are the row keys of the k-th dimension broken down by
// (group_by, then each of then_by), as reporting names them.
func memberColumns(k int) (code, label string) {
	if k == 0 {
		return "member_code", "member"
	}
	return fmt.Sprintf("member_code_%d", k+1), fmt.Sprintf("member_%d", k+1)
}

// compactGrid is a grid read as the AI Advisor is given it.
func compactGrid(r *reporting.GridResult) map[string]any {
	if r == nil {
		return nil
	}
	if r.GroupBy == nil {
		return compactTotals(r)
	}
	var dims []reporting.Ref
	if r.GroupBy != nil {
		dims = append(dims, *r.GroupBy)
	}
	dims = append(dims, r.ThenBy...)
	var header, keys []string
	for k, d := range dims {
		code, label := memberColumns(k)
		same := true
		for _, row := range r.Rows {
			if fmt.Sprint(row[code]) != fmt.Sprint(row[label]) {
				same = false
				break
			}
		}
		if same {
			header, keys = append(header, d.Name), append(keys, code)
		} else {
			header, keys = append(header, d.Name, d.Name+" code"), append(keys, label, code)
		}
	}
	for _, m := range r.Metrics {
		header = append(header, m.Name)
	}
	rows := make([][]any, 0, len(r.Rows))
	for _, row := range r.Rows {
		out := make([]any, 0, len(keys)+len(r.Metrics))
		for _, k := range keys {
			out = append(out, row[k])
		}
		for _, m := range r.Metrics {
			out = append(out, compactValue(row[m.ID]))
		}
		rows = append(rows, out)
	}
	res := map[string]any{
		"context": r.Context, "source": r.Source, "metrics": r.Metrics, "filters": r.Filters,
		"columns": header, "rows": rows, "read_at": r.ReadAt, "complete": r.Complete, "returned": r.Returned,
		"values": `each row is its members, then one value per metric, in the order of columns: a number, a text, or {"state": …} where there is no value (not 0)`,
	}
	if r.GroupBy != nil {
		res["group_by"] = r.GroupBy
	}
	if len(r.ThenBy) > 0 {
		res["then_by"] = r.ThenBy
	}
	if r.LeavesOnly {
		res["leaves_only"] = true
	}
	if r.NextCursor != "" {
		res["next_cursor"] = r.NextCursor
	}
	if r.Note != "" {
		res["note"] = r.Note
	}
	if len(r.Notes) > 0 {
		res["notes"] = r.Notes
	}
	// How a metric's values are written (a currency, a percentage), where set.
	formats := map[string]any{}
	names := map[string]string{}
	for _, m := range r.Metrics {
		names[m.ID] = m.Name
	}
	for _, c := range r.Columns {
		name, isMetric := names[c.ID]
		if !isMetric || (c.Format == "" && c.Currency == "" && c.Unit == "" && c.Decimals == 0) {
			continue
		}
		f := map[string]any{}
		if c.Format != "" {
			f["format"] = c.Format
		}
		if c.Decimals != 0 {
			f["decimals"] = c.Decimals
		}
		if c.Currency != "" {
			f["currency"] = c.Currency
		}
		if c.Unit != "" {
			f["unit"] = c.Unit
		}
		formats[name] = f
	}
	if len(formats) > 0 {
		res["formats"] = formats
	}
	return res
}

// compactTotals is a read with no breakdown: one row per metric, its name
// then its value (reporting gives each as {"metric_id", "metric", "value",
// "format", "currency"}).
func compactTotals(r *reporting.GridResult) map[string]any {
	rows := make([][]any, 0, len(r.Rows))
	formats := map[string]any{}
	for _, row := range r.Rows {
		name := fmt.Sprint(row["metric"])
		rows = append(rows, []any{name, compactValue(row["value"])})
		f := map[string]any{}
		if v, _ := row["format"].(string); v != "" {
			f["format"] = v
		}
		if v, _ := row["currency"].(string); v != "" {
			f["currency"] = v
		}
		if len(f) > 0 {
			formats[name] = f
		}
	}
	res := map[string]any{
		"context": r.Context, "source": r.Source, "metrics": r.Metrics, "filters": r.Filters,
		"columns": []string{"metric", "value"}, "rows": rows, "read_at": r.ReadAt, "complete": r.Complete, "returned": r.Returned,
		"values": `one row per metric: its name, then its value for the filtered slice: a number, a text, or {"state": …} where there is none (not 0)`,
	}
	if len(formats) > 0 {
		res["formats"] = formats
	}
	if r.Note != "" {
		res["note"] = r.Note
	}
	if len(r.Notes) > 0 {
		res["notes"] = r.Notes
	}
	return res
}

// compactComparison is a comparison as the AI Advisor is given it: the same
// table form, a row per member with the current value, the baseline's, the
// difference and the change in percent.
func compactComparison(c *reporting.Comparison) map[string]any {
	if c == nil {
		return nil
	}
	row := func(r reporting.ComparisonRow) []any {
		out := []any{r.Code, r.Label, compactValue(r.Current), compactValue(r.Baseline), nil, nil}
		if r.Difference != nil {
			out[4] = roundSig(*r.Difference)
		}
		if r.Percent != nil {
			out[5] = roundSig(*r.Percent)
		}
		if r.Note != "" {
			out = append(out, r.Note)
		}
		return out
	}
	rows := make([][]any, 0, len(c.Rows))
	for _, r := range c.Rows {
		rows = append(rows, row(r))
	}
	res := map[string]any{
		"context": c.Context, "current": c.Current, "baseline": c.Baseline, "read_at": c.ReadAt, "notes": c.Notes,
		"columns": []string{"code", "label", "current", "baseline", "difference", "percent_change", "note"},
		"rows":    rows,
		"values":  `a number, a text, or {"state": …} where there is no value (not 0); difference and percent_change are empty where either has none`,
	}
	if c.GroupBy != nil {
		res["group_by"] = c.GroupBy
	}
	if len(c.ThenBy) > 0 {
		res["then_by"] = c.ThenBy
	}
	if c.Totals != nil {
		res["totals"] = row(*c.Totals)
	}
	return res
}
