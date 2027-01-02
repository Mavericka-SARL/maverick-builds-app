package advisorfig

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func texts(fs []Figure) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Text)
	}
	return strings.Join(out, " | ")
}

// Requirements: CTX-04
func TestExtract(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Germany sold 12,345 units in March 2026.", "12,345"},
		{"Margin is €61,939 and grew 5.2% (about 12k units).", "€61,939 | 5.2% | 12k"},
		{"BEV-007 and SKU-1234 in Q1, H2; gpt-5 is 3rd; v1.5.2", ""},
		{"On 2026-12-30 at 08:10, the 5th working day.", ""},
		{"Between 12,000-13,000 units; a fall of -4.5 %.", "12,000 | -13,000 | -4.5 %"},
		{"Top 5 of 25 combinations, 6 months ahead, in 2027.", "25"},
		{"13. a list item\n14) another", ""},
		{"See [Demand](page:Plan › Demand) and 773840d7-f298-4663-ba60-c8011ba50ad3 or https://x.test/a/123", ""},
		{"Revenue was 1.2m and costs EUR 450.", "1.2m | EUR 450"},
		// Dates with a month's name, as the AI writes what research found.
		{"Paulaner announced it on 28 October 2026, Warsteiner on October 14, 2026 and the 23rd of March.", ""},
		{"Am 28. Oktober 2026; le 15 octobre; Oct. 30th.", ""},
		{"In May 5,000 cases; 25 may fall by 30 March.", "5,000 | 25"},
	}
	for _, c := range cases {
		if got := texts(Extract(c.text)); got != c.want {
			t.Errorf("Extract(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestSupports(t *testing.T) {
	var e Evidence
	e.Add(json.RawMessage(`{"total": 12034.567, "growth": -0.0523, "rows": [{"name": "Store 101", "v": 61939.12}], "note": "planned 4,538 units"}`))
	e.AddNumber(1842)
	cases := []struct {
		text    string
		missing string
	}{
		{"The total is 12,034.57.", ""},
		{"The total is about 12,000.", ""}, // 12,034 rounded to thousands
		{"The total is 12.0k.", ""},        // the same, scaled
		{"Growth was 5.2%, a fall.", ""},   // -0.0523 as a percentage, sign aside
		{"Store 101 earned €61,939.", ""},  // a number in a string, and rounding
		{"4,538 planned, 1,842 saved.", ""},
		{"The total is 12,345.", "12,345"}, // not in the results
		{"Growth was 7%.", "7%"},
		{"Around 15,000.", "15,000"},  // 12,034 is not 15,000 rounded
		{"About 100,000.", "100,000"}, // at least two significant digits must match
	}
	for _, c := range cases {
		if got := texts(e.Unsupported(c.text)); got != c.missing {
			t.Errorf("Unsupported(%q) = %q, want %q", c.text, got, c.missing)
		}
	}
}

// Requirements: CTX-04
func TestCalculate(t *testing.T) {
	cases := []struct {
		expr string
		want float64
	}{
		{"12000 * (1 - 0.05)", 11400},
		{"pct_change(12000, 12600)", 5},
		{"round(61939.123, 2)", 61939.12},
		{"sum(1, 2, 3) / avg(2, 4)", 2},
		{"2 ^ 3 ^ 2", 512},
		{"-max(1, -5, 3) + abs(-2)", -1},
		{"1.5e3 / 3", 500},
	}
	for _, c := range cases {
		got, err := Calculate(c.expr)
		if err != nil || math.Abs(got-c.want) > 1e-9 {
			t.Errorf("Calculate(%q) = %v, %v; want %v", c.expr, got, err, c.want)
		}
	}
	for _, bad := range []string{"1 / 0", "12,000 * 2", "os.exit(1)", "(1 + 2", "", strings.Repeat("(", 300) + "1"} {
		if _, err := Calculate(bad); err == nil {
			t.Errorf("Calculate(%q) gave no error", bad)
		}
	}
}
