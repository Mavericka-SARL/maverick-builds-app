package csvsafe

import "regexp"

// plainNumber is a number as the exports write one: digits with an optional
// sign, one decimal point or comma, and an exponent. A spreadsheet reads it
// as that number, never as a formula.
var plainNumber = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:[.,][0-9]*)?|[.,][0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// Value is Cell for a cell that may hold a number: a plain number, such as
// -5 or +1.5, is written as it is, so it stays a number in the spreadsheet.
func Value(s string) string {
	if plainNumber.MatchString(s) {
		return s
	}
	return Cell(s)
}

// Values is every cell of row through Value.
func Values(row []string) []string {
	out := make([]string, len(row))
	for i, c := range row {
		out[i] = Value(c)
	}
	return out
}

// Unguard undoes Cell when a file is read back in: an apostrophe in front of
// a character that would start a formula is taken away. A spreadsheet keeps
// such an apostrophe as the mark of text, not as part of the text, so a file
// exported here and imported again gives back what was exported.
func Unguard(s string) string {
	if len(s) > 1 && s[0] == '\'' {
		switch s[1] {
		case '=', '+', '-', '@', '\t', '\r':
			return s[1:]
		}
	}
	return s
}
