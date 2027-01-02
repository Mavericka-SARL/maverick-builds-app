// Package advisorfig checks the figures in the AI Advisor's answers
// (docs/ADVISOR_FORECASTING_PLAN.md, stage 7): every figure an answer gives
// must be found in a tool result of its turn, the context it was given or what
// the person typed, or the answer is held back. Figures the Advisor works out
// itself come from its calculate tool (Calculate), so they are results too.
//
// Both the Advisor service (to correct an answer before giving it) and the
// gateway (which decides) use it; the gateway's check is the one that counts.
package advisorfig

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Figure is one number written in an answer.
type Figure struct {
	Text    string  `json:"text"`    // as written, e.g. "€61,939", "5.2%", "12k"
	Value   float64 `json:"value"`   // the number written, before its scale: 61939, 5.2, 12
	Scale   float64 `json:"scale"`   // 1, 1e3 (k), 1e6 (m, million), 1e9 (bn, billion)
	Percent bool    `json:"percent"` // written with % or "percent"
	// tolerance is how far the figure may be from a result and still be that
	// result as written: half a unit of the last digit shown, or of the last
	// non-zero one for a whole number written with trailing zeros (12,000 is
	// 12,034 rounded), keeping at least two significant digits.
	tolerance float64
}

// masks are written forms whose digits are not figures: dates, times, and
// ranges of periods.
var masks = []*regexp.Regexp{
	regexp.MustCompile(`\]\([^)]*\)`),                                            // a markdown link's target
	regexp.MustCompile(`\bhttps?://\S+`),                                         // an address
	regexp.MustCompile(`\b[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}\b`), // an id
	regexp.MustCompile(`\b\d{4}-\d{2}(-\d{2})?(T[\d:.]+Z?)?\b`),                  // 2026-12, 2026-12-30, ISO times
	regexp.MustCompile(`\b\d{1,2}[./]\d{1,2}[./]\d{2,4}\b`),                      // 30.12.2026, 12/30/26
	regexp.MustCompile(`\b\d{1,2}:\d{2}(:\d{2})?(\s?[AaPp][Mm])?\b`),             // 08:10, 8:10 pm
	// 28 October, 28. Oktober, 1er janvier, 3rd of March: a day before a
	// month's name. Names in English and German start with a capital, so
	// "may" the verb is not a month; French ones are written small.
	regexp.MustCompile(`\b\d{1,2}(?:st|nd|rd|th|er)?\.?\s+(?:of\s+)?` + monthName + `\b`),
}

// monthName is a month's name in English, German or French.
const monthName = `(?:Jan(?:uary|uar)?|Feb(?:ruary|ruar)?|Mar(?:ch)?|März|Apr(?:il)?|May|Mai|Jun[ei]?|Jul[iy]?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|O[ck]t(?:ober)?|Nov(?:ember)?|De[cz](?:ember)?|janvier|février|mars|avril|mai|juin|juillet|août|septembre|octobre|novembre|décembre)`

// monthDay is a day after a month's name (October 28, Oct. 28th); with a
// thousands group after it ("In May 5,000 cases") it is a figure after a
// month, and is not masked.
var monthDay = regexp.MustCompile(`\b` + monthName + `\.?\s+\d{1,2}(?:st|nd|rd|th)?\b(?:,\d{3})?`)

// number is a figure as written: an optional sign and currency, digits with
// optional thousands separators and decimals, and an optional scale or
// percent.
var number = regexp.MustCompile(`(?i)([-−+]?)([€$£¥₹]|\b(?:EUR|USD|GBP|CHF|JPY)\s?)?(\d{1,3}(?:,\d{3})+|\d+)(\.\d+)?(\s?(?:%|percent\b|pp\b|bn\b|billion\b|mn\b|million\b|m\b|k\b|thousand\b))?`)

// scan finds every number in text, after masking dates and times. strict
// leaves out what an answer may write without evidence (see exempt).
func scan(text string, strict bool) []Figure {
	for _, m := range masks {
		text = m.ReplaceAllStringFunc(text, func(s string) string { return strings.Repeat(" ", len(s)) })
	}
	text = monthDay.ReplaceAllStringFunc(text, func(s string) string {
		if strings.Contains(s, ",") {
			return s
		}
		return strings.Repeat(" ", len(s))
	})
	var out []Figure
	for _, loc := range number.FindAllStringSubmatchIndex(text, -1) {
		start, end := loc[0], loc[1]
		if partOfName(text, start, loc[6], end, loc[10] >= 0) {
			continue
		}
		whole := strings.ReplaceAll(text[loc[6]:loc[7]], ",", "")
		frac := ""
		if loc[8] >= 0 {
			frac = text[loc[8]+1 : loc[9]]
		}
		v, err := strconv.ParseFloat(whole+"."+frac+"0", 64)
		if err != nil {
			continue
		}
		f := Figure{Text: strings.TrimSpace(text[start:end]), Value: v, Scale: 1}
		if loc[10] >= 0 {
			switch suffix := strings.ToLower(strings.TrimSpace(text[loc[10]:loc[11]])); suffix {
			case "%", "percent", "pp":
				f.Percent = true
			case "k", "thousand":
				f.Scale = 1e3
			case "m", "mn", "million":
				f.Scale = 1e6
			case "bn", "billion":
				f.Scale = 1e9
			}
		}
		currency := loc[4] >= 0
		if strict && exempt(text, start, f, frac, currency) {
			continue
		}
		f.tolerance = tolerance(whole, frac)
		out = append(out, f)
	}
	return out
}

// partOfName reports digits that belong to a name or code rather than a
// figure: BEV-007, Q1, H2, gpt-5, 3rd, 10x, v2. A hyphen after a figure is a
// range (12,000-13,000), after a letter a code.
func partOfName(text string, start, digitsAt, end int, suffix bool) bool {
	before, size := utf8.DecodeLastRuneInString(text[:start])
	first, _ := utf8.DecodeRuneInString(text[start:])
	joined := func(r rune) bool { return r == '-' || r == '−' || r == '/' || r == '#' }
	signed := digitsAt > start && (joined(first) || first == '+')
	if size > 0 && !signed && (unicode.IsLetter(before) || unicode.IsDigit(before) || before == '_' || before == '.') {
		return true
	}
	switch {
	case signed: // a sign joined to a word is a code's hyphen; to a figure, a range
		if size > 0 && unicode.IsLetter(before) {
			return true
		}
	case size > 0 && joined(before):
		if r2, s2 := utf8.DecodeLastRuneInString(text[:start-size]); s2 > 0 && unicode.IsLetter(r2) {
			return true
		}
	}
	if !suffix { // a letter straight after the digits makes them part of a word
		if r, n := utf8.DecodeRuneInString(text[end:]); n > 0 && (unicode.IsLetter(r) || r == '_') {
			return true
		}
		// 1.5.2 and the like: a version, not a figure.
		if strings.HasPrefix(text[end:], ".") && len(text) > end+1 && text[end+1] >= '0' && text[end+1] <= '9' {
			return true
		}
	}
	return false
}

// exempt reports what an answer may write without evidence: a whole number up
// to 12 with no percent, scale or currency (counts, months, list numbers), a
// year, and a list's number at the start of a line.
func exempt(text string, start int, f Figure, frac string, currency bool) bool {
	plain := !f.Percent && f.Scale == 1 && !currency && frac == ""
	if !plain {
		return false
	}
	if f.Value <= 12 {
		return true
	}
	if f.Value >= 1900 && f.Value <= 2100 && !strings.Contains(f.Text, ",") {
		return true
	}
	lineStart := strings.LastIndexByte(text[:start], '\n') + 1
	if strings.TrimSpace(text[lineStart:start]) == "" {
		rest := text[start+len(f.Text):]
		if strings.HasPrefix(rest, ". ") || strings.HasPrefix(rest, ") ") {
			return true
		}
	}
	return false
}

// tolerance is half a unit of the last digit written, or of the last
// non-zero digit of a whole number written with trailing zeros, keeping two
// significant digits.
func tolerance(whole, frac string) float64 {
	if frac != "" {
		return 0.5 * math.Pow(10, -float64(len(frac)))
	}
	trimmed := strings.TrimLeft(whole, "0")
	zeros := len(trimmed) - len(strings.TrimRight(trimmed, "0"))
	if keep := len(trimmed) - 2; zeros > keep {
		zeros = max(keep, 0)
	}
	return 0.5 * math.Pow(10, float64(zeros))
}

// Extract returns the figures of an answer that need evidence.
func Extract(text string) []Figure { return scan(text, true) }

// Evidence is the numbers an answer's figures may come from, sorted by size.
type Evidence struct{ values []float64 }

// Add adds every number in a JSON value: its numbers, and the numbers written
// in its strings.
func (e *Evidence) Add(raw json.RawMessage) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		e.AddText(string(raw))
		return
	}
	e.walk(v)
}

func (e *Evidence) walk(v any) {
	switch t := v.(type) {
	case float64:
		e.values = append(e.values, math.Abs(t))
	case string:
		e.AddText(t)
	case []any:
		for _, x := range t {
			e.walk(x)
		}
	case map[string]any:
		for _, x := range t {
			e.walk(x)
		}
	}
}

// AddText adds every number written in text.
func (e *Evidence) AddText(text string) {
	for _, f := range scan(text, false) {
		e.values = append(e.values, math.Abs(f.Value*f.Scale))
	}
}

// AddNumber adds one number.
func (e *Evidence) AddNumber(v float64) { e.values = append(e.values, math.Abs(v)) }

// Len is how many numbers the evidence holds.
func (e *Evidence) Len() int { return len(e.values) }

func (e *Evidence) sorted() []float64 {
	if !sort.Float64sAreSorted(e.values) {
		sort.Float64s(e.values)
	}
	return e.values
}

// has reports a number within [v-tol, v+tol].
func (e *Evidence) has(v, tol float64) bool {
	vals := e.sorted()
	tol += 1e-9 * math.Max(1, v)
	i := sort.SearchFloat64s(vals, v-tol)
	return i < len(vals) && vals[i] <= v+tol
}

// Supports reports whether f is one of the evidence's numbers as written:
// sign aside (a fall of 5% is -0.05 in the data), rounded as the answer
// rounds it, and a percentage either as a fraction or as written.
func (e *Evidence) Supports(f Figure) bool {
	v, tol := math.Abs(f.Value)*f.Scale, f.tolerance*f.Scale
	if e.has(v, tol) {
		return true
	}
	return f.Percent && e.has(v/100, tol/100)
}

// HasValue reports whether a value to be written is one of the evidence's
// numbers: exactly, or a whole number the result rounds to; a whole number up
// to 12 (a flag, a count) needs no evidence.
func (e *Evidence) HasValue(v float64) bool {
	a := math.Abs(v)
	if a == math.Trunc(a) && a <= 12 {
		return true
	}
	tol := 0.005
	if a == math.Trunc(a) {
		tol = 0.5
	}
	return e.has(a, tol)
}

// Unsupported returns the figures of text the evidence does not hold.
func (e *Evidence) Unsupported(text string) []Figure {
	var out []Figure
	seen := map[string]bool{}
	for _, f := range Extract(text) {
		if seen[f.Text] || e.Supports(f) {
			continue
		}
		seen[f.Text] = true
		out = append(out, f)
	}
	return out
}
