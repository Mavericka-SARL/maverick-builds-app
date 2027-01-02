package gateway

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// thousandsWithDecimals is a figure written with thousands separators and
// decimals: 74,015.8, €78,298.64, 1,234.5%.
var thousandsWithDecimals = regexp.MustCompile(`\d{1,3}(?:,\d{3})+\.\d+`)

// wholeFromThousand writes every figure of 1,000 or more in s whole, as the
// console writes them (owner, 2026-11-20: values of 1,000 and more are whole
// everywhere). The AI Advisor is told so, yet a finding it kept still read
// "€74,015.8 margin" on a dashboard (UAT CON-05, 2027-01-01): what it writes
// for people to read (answers, findings, notifications, proposals) passes
// here once its figures have been checked, so the rule holds whatever the
// model does. A figure inside a longer run of digits and separators (a code
// or a version such as 1,234.5.6) is left as it is.
func wholeFromThousand(s string) string {
	if !strings.Contains(s, ",") {
		return s
	}
	locs := thousandsWithDecimals.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, l := range locs {
		start, end := l[0], l[1]
		if start > 0 && isFigureChar(s[start-1]) {
			continue
		}
		if end < len(s) && (s[end] >= '0' && s[end] <= '9' ||
			(s[end] == '.' || s[end] == ',') && end+1 < len(s) && s[end+1] >= '0' && s[end+1] <= '9') {
			continue
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(s[start:end], ",", ""), 64)
		if err != nil {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(groupThousands(int64(math.Round(v))))
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isFigureChar(c byte) bool { return c >= '0' && c <= '9' || c == '.' || c == ',' }

// groupThousands writes n with a comma between each group of three digits.
func groupThousands(n int64) string {
	d := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(d, "-")
	d = strings.TrimPrefix(d, "-")
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, c := range d {
		if i > 0 && (len(d)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}
