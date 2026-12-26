package csvsafe

import "testing"

func TestCell(t *testing.T) {
	for in, want := range map[string]string{
		"":                           "",
		"Anna Berg":                  "Anna Berg",
		`=HYPERLINK("http://x","a")`: `'=HYPERLINK("http://x","a")`,
		"+1-555":                     "'+1-555",
		"-2+3":                       "'-2+3",
		"@SUM(A1)":                   "'@SUM(A1)",
		"\t=1":                       "'\t=1",
		"a=1":                        "a=1",
	} {
		if got := Cell(in); got != want {
			t.Errorf("Cell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValueKeepsNumbers(t *testing.T) {
	for in, want := range map[string]string{
		"-5":       "-5",
		"+1.5":     "+1.5",
		"-1234,50": "-1234,50",
		"-.5":      "-.5",
		"1e-3":     "1e-3",
		"-2+3":     "'-2+3",
		"+1-555":   "'+1-555",
		"-Inf":     "'-Inf",
		"=1+1":     "'=1+1",
		"- none -": "'- none -",
		"Acme":     "Acme",
	} {
		if got := Value(in); got != want {
			t.Errorf("Value(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnguardGivesBackWhatWasWritten(t *testing.T) {
	for _, s := range []string{"", "'", "Anna Berg", "-5", "=1+1", `=HYPERLINK("http://x","a")`, "@SUM(A1)", "+1-555", "\t=1", "it's", "'quoted'"} {
		if got := Unguard(Value(s)); got != s {
			t.Errorf("Unguard(Value(%q)) = %q", s, got)
		}
	}
	if got := Unguard("'=1"); got != "=1" {
		t.Errorf("Unguard('=1) = %q", got)
	}
}
