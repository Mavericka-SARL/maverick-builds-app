package gateway

import (
	"encoding/json"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/reporting"
)

// A large proposal's tool result stays small enough for the AI to read
// whole: a count, the first cells and the totals, not every cell.
func TestProposalCellsForAI(t *testing.T) {
	var cells []proposalCell
	two := 2.0
	for i := 0; i < 150; i++ {
		c := proposalCell{GridID: "3798fe7e-2695-4744-b2f6-287cfbb11d7f", MetricID: "54b3a372-a54c-4fac-b9fa-4ec4ad2b040c",
			Members: map[string]string{"53be88da-ff0f-4294-9c32-81bbeead30b0": "DE", "bfda910a-3c06-4797-bd0c-badfc37f6fef": "2027-01",
				"ca232516-82fb-4c6f-95e4-8dda493fed4f": "DAI-001", "d013fc75-2745-4d22-aa61-a3b0b4756fc9": "FORECAST"},
			After: 10, Label: "Units (planned) · Germany · 2027-01 · Milk 1 l · Forecast"}
		if i%2 == 0 {
			c.Before = &two
		}
		cells = append(cells, c)
	}
	out := proposalCellsForAI(cells)
	raw, _ := json.Marshal(out)
	if len(raw) > 20000 || out["cell_count"] != 150 || out["total_proposed"] != 1500.0 || out["total_now"] != 150.0 || out["blank_now"] != 75 {
		t.Fatalf("%d bytes: %v %v %v %v", len(raw), out["cell_count"], out["total_proposed"], out["total_now"], out["blank_now"])
	}
	if few := proposalCellsForAI(cells[:3]); len(few["cells"].([]proposalCell)) != 3 || few["cell_count"] != nil {
		t.Fatalf("a small proposal: %v", few)
	}
}

// Every kind a finding may have is named in a notification's outside text
// (a hypothesis was sent as "A  about …" before it had a word).
func TestInsightKindWords(t *testing.T) {
	for kind := range insightKinds {
		if insightKindWord[kind] == "" {
			t.Errorf("kind %q has no word for notifications", kind)
		}
	}
	if got := kindWord("something new"); got != "finding" {
		t.Errorf("unknown kind: got %q, want finding", got)
	}
}

// A grid read as the AI Advisor gets it: a table whose columns are named
// once, the same members and values as the full result, in fewer bytes.
func TestCompactGrid(t *testing.T) {
	v1, v2 := 463.302109054849, 408.0
	res := &reporting.GridResult{
		Metrics: []reporting.Ref{{ID: "m-units", Name: "Units"}, {ID: "m-price", Name: "Price"}},
		GroupBy: &reporting.Ref{ID: "d-month", Name: "month"},
		ThenBy:  []reporting.Ref{{ID: "d-product", Name: "product"}},
		Columns: []reporting.Column{{ID: "m-price", Label: "Price", Format: "currency", Currency: "EUR", Decimals: 2}},
		Rows: []reporting.Row{
			{"member": "2027-01", "member_code": "2027-01", "member_2": "Cola Classic 1.5 l", "member_code_2": "BEV-001",
				"m-units": reporting.Value{Value: &v1, State: "ok"}, "m-price": reporting.Value{State: "no_value"}},
			{"member": "2027-02", "member_code": "2027-02", "member_2": "Cola Zero 1.5 l", "member_code_2": "BEV-002",
				"m-units": reporting.Value{Value: &v2, State: "ok"}, "m-price": reporting.Value{State: "hidden"}},
		},
	}
	got := compactGrid(res)
	cols, _ := json.Marshal(got["columns"])
	if string(cols) != `["month","product","product code","Units","Price"]` {
		t.Fatalf("columns: %s", cols)
	}
	rows, _ := json.Marshal(got["rows"])
	if string(rows) != `[["2027-01","Cola Classic 1.5 l","BEV-001",463.3021091,{"state":"no_value"}],["2027-02","Cola Zero 1.5 l","BEV-002",408,{"state":"hidden"}]]` {
		t.Fatalf("rows: %s", rows)
	}
	if f, _ := json.Marshal(got["formats"]); string(f) != `{"Price":{"currency":"EUR","decimals":2,"format":"currency"}}` {
		t.Fatalf("formats: %s", f)
	}
	full, _ := json.Marshal(res)
	small, _ := json.Marshal(got)
	if len(small) >= len(full) {
		t.Fatalf("not smaller: %d ≥ %d bytes", len(small), len(full))
	}
}

// A read with no breakdown keeps its totals (they were sent as null, found
// making demo video 9: reporting gives them one row per metric).
func TestCompactGridTotals(t *testing.T) {
	v := 468.876
	res := &reporting.GridResult{
		Metrics: []reporting.Ref{{ID: "m-units", Name: "Units (planned)"}, {ID: "m-price", Name: "Price"}},
		Rows: []reporting.Row{
			{"metric_id": "m-units", "metric": "Units (planned)", "value": reporting.Value{Value: &v, State: "ok"}, "format": "number", "currency": ""},
			{"metric_id": "m-price", "metric": "Price", "value": reporting.Value{State: "no_value"}, "format": "currency", "currency": "EUR"},
		},
	}
	got := compactGrid(res)
	rows, _ := json.Marshal(got["rows"])
	if string(rows) != `[["Units (planned)",468.876],["Price",{"state":"no_value"}]]` {
		t.Fatalf("rows: %s", rows)
	}
	raw, _ := json.Marshal(got)
	if n := firstValue(raw); n != 468.876 {
		t.Fatalf("the test helper reads %v", n)
	}
}

// The calculator works out several figures in one call, each beside its
// name; one that cannot be worked out says why without failing the rest.
func TestCalculateFigures(t *testing.T) {
	raw := json.RawMessage(`{"figures":[{"what":"promotion margin","expression":"0.73 - 0.15 * 0.93"},{"what":"bad","expression":"1 / "},{"what":"return","expression":"round((578.93 - 411.36) * 0.5905 / 3080.76, 3)"}]}`)
	got, err := calculateFigures(raw)
	if err != nil {
		t.Fatal(err)
	}
	figs := got.(map[string]any)["figures"].([]map[string]any)
	if len(figs) != 3 || figs[0]["result"] != 0.5905 || figs[1]["error"] == nil || figs[2]["result"] != 0.032 {
		t.Fatalf("figures: %v", figs)
	}
	one, err := calculateFigures(json.RawMessage(`{"expression":"2 + 3","what":"sum"}`))
	if err != nil || one.(map[string]any)["result"] != 5.0 {
		t.Fatalf("one figure: %v %v", one, err)
	}
	if _, err := calculateFigures(json.RawMessage(`{}`)); err == nil {
		t.Fatal("nothing to work out was accepted")
	}
}

// Figures of 1,000 and more are written whole in what the AI Advisor keeps
// for people (UAT CON-05); a code, a version or a smaller figure is not
// touched.
func TestWholeFromThousand(t *testing.T) {
	for in, want := range map[string]string{
		"proven optimal at €74,015.8 margin.":          "proven optimal at €74,016 margin.",
		"€78,298.64 against €74,015.80; gap €4,282.84": "€78,299 against €74,016; gap €4,283",
		"-1,234.5 units, 12,345.5% and 1,000.4":        "-1,235 units, 12,346% and 1,000",
		"463.3 units, up 13.6%; 8,544 planned":         "463.3 units, up 13.6%; 8,544 planned",
		"release 1,234.5.6 and 21,234.56,7 stay":       "release 1,234.5.6 and 21,234.56,7 stay",
		"1,999.5 rounds up to 2,000; (3,141.59)":       "2,000 rounds up to 2,000; (3,142)",
		"no figures here":                              "no figures here",
	} {
		if got := wholeFromThousand(in); got != want {
			t.Errorf("wholeFromThousand(%q) = %q, want %q", in, got, want)
		}
	}
}

// A value the AI Advisor proposes keeps what a typed value keeps: 15
// significant digits, not a float's noise (UAT FCT-05).
func TestSignificant15(t *testing.T) {
	for in, want := range map[float64]float64{570.6425347 * 1.3: 741.83529511, 0.1 + 0.2: 0.3, 170.80245777000002: 170.80245777, 463.302109054849: 463.302109054849, -2.5: -2.5} {
		if got := significant15(in); got != want {
			t.Errorf("significant15(%v) = %v, want %v", in, got, want)
		}
	}
}
