package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Moving a model from percent units to fractions (owner decision
// 2026-12-13): a dry run lists what would change and changes nothing; the
// conversion divides the percentage inputs' typed values and their rule
// thresholds by 100, rewrites the formulas it can prove, leaves the rest
// for review, and switches the model; a second conversion is refused.
func TestPercentConversion(t *testing.T) {
	f := setupDimFormulaFixture(t)
	ctx := t.Context()
	metric := func(body map[string]any) string {
		body["revision_id"] = f.revID
		return f.call("POST", "/api/developer/metrics", body)
	}
	growth := metric(map[string]any{"name": "growth", "is_input": true, "format": "percentage", "agg_rule": "average",
		"input_rules": map[string]any{"max": 100}, "highlight_rules": []map[string]any{{"op": ">", "value": 50, "tone": "negative"}}})
	metric(map[string]any{"name": "turnover", "is_input": true, "format": "number"})
	metric(map[string]any{"name": "spend", "is_input": true, "format": "number"})
	margin := metric(map[string]any{"name": "margin_pct", "formula": "(turnover - spend) / turnover * 100", "format": "percentage", "agg_rule": "formula"})
	value := metric(map[string]any{"name": "sales_value", "formula": "turnover * growth / 100", "format": "number"})
	flag := metric(map[string]any{"name": "fast", "formula": "IF(growth > 20, 1, 0)", "format": "number"})
	if _, err := f.pool.Exec(ctx, `INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value)
		VALUES ($1::uuid, $2::uuid, $3::uuid, '{}', 25)`, f.modelID, f.revID, growth); err != nil {
		t.Fatal(err)
	}
	type conversion struct {
		Status     string `json:"status"`
		Conversion struct {
			Values   []map[string]any                         `json:"values"`
			Formulas []struct{ Metric, Before, After string } `json:"formulas"`
			Rules    []struct{ Metric, Rule string }          `json:"rules"`
			Review   []struct{ Metric, Reason string }        `json:"review"`
		} `json:"conversion"`
	}
	convert := func(dry bool) (int, conversion) {
		t.Helper()
		status, raw := f.req("POST", "/api/developer/models/"+f.modelID+"/percent-conversion", map[string]any{"dry_run": dry})
		var c conversion
		_ = json.Unmarshal(raw, &c)
		return status, c
	}
	read := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := f.pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	check := func(c conversion) {
		t.Helper()
		if len(c.Conversion.Values) != 1 || c.Conversion.Values[0]["metric"] != "growth" {
			t.Errorf("values: %v, want growth's one cell", c.Conversion.Values)
		}
		formulas := map[string]string{}
		for _, fc := range c.Conversion.Formulas {
			formulas[fc.Metric] = fc.After
		}
		if formulas["margin_pct"] != "(turnover - spend) / turnover" || formulas["sales_value"] != "turnover * growth" || len(formulas) != 2 {
			t.Errorf("formulas: %v", formulas)
		}
		rules := []string{}
		for _, r := range c.Conversion.Rules {
			rules = append(rules, r.Metric+":"+r.Rule)
		}
		if strings.Join(rules, ",") != "growth:input_rules,growth:highlight_rules" {
			t.Errorf("rules: %v", rules)
		}
		if len(c.Conversion.Review) != 1 || c.Conversion.Review[0].Metric != "fast" {
			t.Errorf("review: %v, want fast (a threshold in percent units)", c.Conversion.Review)
		}
	}

	status, dry := convert(true)
	if status != http.StatusOK || dry.Status != "valid" {
		t.Fatalf("dry run: %d %+v", status, dry)
	}
	check(dry)
	if got := read(`SELECT percent_mode FROM core.model WHERE id=$1::uuid`, f.modelID); got != "units" {
		t.Errorf("after a dry run the model holds %q, want units", got)
	}
	if got := read(`SELECT value::text FROM runtime.fact_input WHERE metric_id=$1::uuid`, growth); got != "25" {
		t.Errorf("after a dry run growth holds %s, want 25", got)
	}

	status, done := convert(false)
	if status != http.StatusOK || done.Status != "converted" {
		t.Fatalf("conversion: %d %+v", status, done)
	}
	check(done)
	for what, want := range map[string]string{
		read(`SELECT percent_mode FROM core.model WHERE id=$1::uuid`, f.modelID):                      "fractions",
		read(`SELECT value::float8::text FROM runtime.fact_input WHERE metric_id=$1::uuid`, growth):   "0.25",
		read(`SELECT formula FROM model.metric_def WHERE id=$1::uuid`, margin):                        "(turnover - spend) / turnover",
		read(`SELECT formula FROM model.metric_def WHERE id=$1::uuid`, value):                         "turnover * growth",
		read(`SELECT formula FROM model.metric_def WHERE id=$1::uuid`, flag):                          "IF(growth > 20, 1, 0)",
		read(`SELECT (input_rules->>'max') FROM model.metric_def WHERE id=$1::uuid`, growth):          "1",
		read(`SELECT (highlight_rules->0->>'value') FROM model.metric_def WHERE id=$1::uuid`, growth): "0.5",
	} {
		if what != want {
			t.Errorf("after the conversion: %q, want %q", what, want)
		}
	}
	if status, _ := convert(true); status != http.StatusConflict {
		t.Errorf("a second conversion: %d, want 409", status)
	}
}
