// Package csvsafe keeps a text cell of a CSV file from being read as a
// formula when the file is opened in a spreadsheet ("CSV injection"): a cell
// that starts with =, +, -, @, a tab or a carriage return is a formula to
// Excel, LibreOffice and Google Sheets, and one written by somebody else can
// fetch from the web or run commands when the file is opened.
package csvsafe

// Cell is s as a spreadsheet keeps it, as text: one that would start a
// formula gets a leading apostrophe, which spreadsheets do not show. For text
// only: a number written as text, such as -5, would keep the apostrophe.
func Cell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// Row is every cell of row through Cell.
func Row(row []string) []string {
	out := make([]string, len(row))
	for i, c := range row {
		out[i] = Cell(c)
	}
	return out
}
