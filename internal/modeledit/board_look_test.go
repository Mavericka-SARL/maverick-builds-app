package modeledit

import "testing"

// A board's colours reach a style only as colours, and its column width
// stays in a range a card can be read in.
func TestCheckBoardLook(t *testing.T) {
	ok := []BoardSettings{
		{},
		{CardColor: "#fff"},
		{CardColor: "#2f80ed", ColumnBackground: "#2f80ed33"},
		{CardColor: "rgb(47, 128, 237)", ColumnBackground: "hsl(210 40% 96%)"},
		{CardColor: "rgba(47,128,237,0.2)"},
		{ColumnBackground: "teal"},
		{ColumnWidth: BoardColumnWidthMin},
		{ColumnWidth: BoardColumnWidthMax},
	}
	for _, b := range ok {
		if err := checkBoardLook(&b); err != nil {
			t.Errorf("%+v refused: %v", b, err)
		}
	}
	bad := []BoardSettings{
		{CardColor: "red; background: url(x)"},
		{CardColor: "url(https://example.com/a.png)"},
		{ColumnBackground: "#12345"},
		{ColumnBackground: "expression(alert(1))"},
		{ColumnWidth: 40},
		{ColumnWidth: 5000},
	}
	for _, b := range bad {
		if err := checkBoardLook(&b); err == nil {
			t.Errorf("%+v accepted", b)
		}
	}
}
