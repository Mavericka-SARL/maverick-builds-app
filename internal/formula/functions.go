package formula

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// builtins maps UPPER-CASE function names to implementations.
// Lazy functions receive unevaluated []Node; eager helpers call evalArgs.
// It is initialised at declaration so every file's init can add to it,
// whatever order the files' init functions run in.
var builtins = map[string]CustomFunc{}

func init() {
	for name, fn := range map[string]CustomFunc{
		// Logic — lazy
		"IF":       fnIF,
		"IFS":      fnIFS,
		"AND":      fnAND,
		"OR":       fnOR,
		"NOT":      fnNOT,
		"IFERROR":  fnIFERROR,
		"IFNA":     fnIFNA,
		"SWITCH":   fnSWITCH,
		"ISBLANK":  fnISBLANK,
		"ISNUMBER": fnISNUMBER,
		"ISTEXT":   fnISTEXT,
		"ISERROR":  fnISERROR,
		"ISNA":     fnISNA,
		"NA":       fnNA,
		"CHOOSE":   fnCHOOSE,

		// Math
		"ABS":       fnABS,
		"INT":       fnINT,
		"ROUND":     fnROUND,
		"ROUNDUP":   fnROUNDUP,
		"ROUNDDOWN": fnROUNDDOWN,
		"CEILING":   fnCEILING,
		"FLOOR":     fnFLOOR,
		"MOD":       fnMOD,
		"POWER":     fnPOWER,
		"SQRT":      fnSQRT,

		// Aggregation
		"SUM":     fnSUM,
		"AVERAGE": fnAVERAGE,
		"MIN":     fnMIN,
		"MAX":     fnMAX,
		"COUNT":   fnCOUNT,
		"COUNTA":  fnCOUNTA,

		// Text
		"CONCAT":     fnCONCAT,
		"TEXTJOIN":   fnTEXTJOIN,
		"LEN":        fnLEN,
		"LEFT":       fnLEFT,
		"RIGHT":      fnRIGHT,
		"MID":        fnMID,
		"UPPER":      fnUPPER,
		"LOWER":      fnLOWER,
		"TRIM":       fnTRIM,
		"TEXT":       fnTEXT,
		"VALUE":      fnVALUE,
		"SUBSTITUTE": fnSUBSTITUTE,

		// Date
		"TODAY":       fnTODAY,
		"DATE":        fnDATE,
		"YEAR":        fnYEAR,
		"MONTH":       fnMONTH,
		"DAY":         fnDAY,
		"DAYS":        fnDAYS,
		"WEEKDAY":     fnWEEKDAY,
		"WEEKNUM":     fnWEEKNUM,
		"ISOWEEKNUM":  fnISOWEEKNUM,
		"EDATE":       fnEDATE,
		"EOMONTH":     fnEOMONTH,
		"DAYSINMONTH": fnDAYSINMONTH,
		"DAYSINYEAR":  fnDAYSINYEAR,
	} {
		builtins[name] = fn
	}
}

// ── Logic ────────────────────────────────────────────────────────────────────

func fnIF(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("IF", args, 2, 3); ferr != nil {
		return ErrorVal(ferr)
	}
	cond := ctx.eval(args[0])
	if cond.IsError() {
		return cond
	}
	if cond.Bool() {
		return ctx.evalOperand(args[1])
	}
	if len(args) == 3 {
		return ctx.evalOperand(args[2])
	}
	return BoolVal(false)
}

func fnIFS(ctx *EvalContext, args []Node) Value {
	if len(args) < 2 || len(args)%2 != 0 {
		return ErrorVal(errValue("IFS: requires pairs of condition, value"))
	}
	for i := 0; i < len(args); i += 2 {
		cond := ctx.eval(args[i])
		if cond.IsError() {
			return cond
		}
		if cond.Bool() {
			return ctx.evalOperand(args[i+1])
		}
	}
	return ErrorVal(ErrNA)
}

func fnAND(ctx *EvalContext, args []Node) Value {
	if len(args) == 0 {
		return ErrorVal(errValue("AND: requires at least one argument"))
	}
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			return v
		}
		if !v.Bool() {
			return BoolVal(false)
		}
	}
	return BoolVal(true)
}

func fnOR(ctx *EvalContext, args []Node) Value {
	if len(args) == 0 {
		return ErrorVal(errValue("OR: requires at least one argument"))
	}
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			return v
		}
		if v.Bool() {
			return BoolVal(true)
		}
	}
	return BoolVal(false)
}

func fnNOT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("NOT", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	return BoolVal(!v.Bool())
}

func fnIFERROR(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("IFERROR", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.evalOperand(args[0])
	if v.IsError() {
		return ctx.evalOperand(args[1])
	}
	return v
}

// fnISBLANK is TRUE where its argument has no value: an input cell nobody
// entered (EvalContext.Blank), an unset property, an empty text. An error
// is not blank, as in Excel.
func fnISBLANK(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ISBLANK", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.evalOperand(args[0])
	return BoolVal(v.IsBlank() || (v.Kind() == KindString && v.String() == ""))
}

func fnIFNA(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("IFNA", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.evalOperand(args[0])
	if v.IsError() && v.err.Code == "#N/A" {
		return ctx.evalOperand(args[1])
	}
	return v
}

func fnSWITCH(ctx *EvalContext, args []Node) Value {
	if len(args) < 3 {
		return ErrorVal(errValue("SWITCH: requires at least 3 arguments"))
	}
	expr := ctx.eval(args[0])
	if expr.IsError() {
		return expr
	}
	// pairs: value, result; optional default at end (odd total args)
	i := 1
	for i+1 < len(args) {
		matchVal := ctx.eval(args[i])
		if matchVal.IsError() {
			return matchVal
		}
		cmp, ferr := compareValues(expr, matchVal)
		if ferr != nil {
			return ErrorVal(ferr)
		}
		if cmp == 0 {
			return ctx.evalOperand(args[i+1])
		}
		i += 2
	}
	if i < len(args) {
		// default value
		return ctx.evalOperand(args[i])
	}
	return ErrorVal(ErrNA)
}

// ── Math ─────────────────────────────────────────────────────────────────────

func fnABS(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ABS", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(math.Abs(n))
}

func fnINT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("INT", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(math.Floor(n))
}

func fnROUND(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ROUND", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	places, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(decimalRound(n, places, roundHalfAway))
}

func fnROUNDUP(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ROUNDUP", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	places, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(decimalRound(n, places, roundAway))
}

func fnROUNDDOWN(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ROUNDDOWN", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	places, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(decimalRound(n, places, roundToward))
}

func fnCEILING(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("CEILING", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	sig, ok := vals[1].Number()
	if !ok || sig == 0 {
		return ErrorVal(ErrDiv0)
	}
	return NumberVal(significant15(math.Ceil(significant15(n/sig)) * sig))
}

func fnFLOOR(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("FLOOR", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	sig, ok := vals[1].Number()
	if !ok || sig == 0 {
		return ErrorVal(ErrDiv0)
	}
	return NumberVal(significant15(math.Floor(significant15(n/sig)) * sig))
}

func fnMOD(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("MOD", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	d, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	if d == 0 {
		return ErrorVal(ErrDiv0)
	}
	result := n - math.Floor(n/d)*d
	return NumberVal(result)
}

func fnPOWER(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("POWER", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	base, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	exp, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	result := math.Pow(base, exp)
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return ErrorVal(ErrNum)
	}
	return NumberVal(result)
}

func fnSQRT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("SQRT", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	if n < 0 {
		return ErrorVal(ErrNum)
	}
	return NumberVal(math.Sqrt(n))
}

// ── Aggregation ───────────────────────────────────────────────────────────────

func collectNumbers(ctx *EvalContext, args []Node) ([]float64, Value) {
	var nums []float64
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			return nil, v
		}
		if v.IsBlank() {
			continue
		}
		n, ok := v.Number()
		if !ok {
			return nil, ErrorVal(ErrValue)
		}
		nums = append(nums, n)
	}
	return nums, Value{}
}

func fnSUM(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("SUM", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	nums, errv := collectNumbers(ctx, args)
	if errv.IsError() {
		return errv
	}
	var sum float64
	for _, n := range nums {
		sum += n
	}
	return NumberVal(sum)
}

func fnAVERAGE(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("AVERAGE", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	nums, errv := collectNumbers(ctx, args)
	if errv.IsError() {
		return errv
	}
	if len(nums) == 0 {
		return ErrorVal(ErrDiv0)
	}
	var sum float64
	for _, n := range nums {
		sum += n
	}
	return NumberVal(sum / float64(len(nums)))
}

func fnMIN(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("MIN", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	nums, errv := collectNumbers(ctx, args)
	if errv.IsError() {
		return errv
	}
	if len(nums) == 0 {
		return NumberVal(0)
	}
	min := nums[0]
	for _, n := range nums[1:] {
		if n < min {
			min = n
		}
	}
	return NumberVal(min)
}

func fnMAX(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("MAX", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	nums, errv := collectNumbers(ctx, args)
	if errv.IsError() {
		return errv
	}
	if len(nums) == 0 {
		return NumberVal(0)
	}
	max := nums[0]
	for _, n := range nums[1:] {
		if n > max {
			max = n
		}
	}
	return NumberVal(max)
}

func fnCOUNT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("COUNT", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	var count float64
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			continue
		}
		if _, ok := v.Number(); ok && !v.IsBlank() {
			count++
		}
	}
	return NumberVal(count)
}

func fnCOUNTA(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("COUNTA", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	var count float64
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			continue
		}
		if !v.IsBlank() {
			count++
		}
	}
	return NumberVal(count)
}

// ── Text ──────────────────────────────────────────────────────────────────────

func fnCONCAT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("CONCAT", args, 1, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	var sb strings.Builder
	for _, a := range args {
		v := ctx.eval(a)
		if v.IsError() {
			return v
		}
		sb.WriteString(v.String())
	}
	return StringVal(sb.String())
}

func fnTEXTJOIN(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("TEXTJOIN", args, 3, -1); ferr != nil {
		return ErrorVal(ferr)
	}
	delimVal := ctx.eval(args[0])
	if delimVal.IsError() {
		return delimVal
	}
	ignoreEmptyVal := ctx.eval(args[1])
	if ignoreEmptyVal.IsError() {
		return ignoreEmptyVal
	}
	delim := delimVal.String()
	ignoreEmpty := ignoreEmptyVal.Bool()

	var parts []string
	for _, a := range args[2:] {
		v := ctx.eval(a)
		if v.IsError() {
			return v
		}
		s := v.String()
		if ignoreEmpty && s == "" {
			continue
		}
		parts = append(parts, s)
	}
	return StringVal(strings.Join(parts, delim))
}

func fnLEN(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("LEN", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	return NumberVal(float64(utf8.RuneCountInString(v.String())))
}

func fnLEFT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("LEFT", args, 1, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	runes := []rune(v.String())
	n := 1
	if len(args) == 2 {
		nv := ctx.eval(args[1])
		if nv.IsError() {
			return nv
		}
		num, ok := nv.Number()
		if !ok {
			return ErrorVal(ErrValue)
		}
		n = int(num)
	}
	if n < 0 {
		return ErrorVal(ErrValue)
	}
	if n > len(runes) {
		n = len(runes)
	}
	return StringVal(string(runes[:n]))
}

func fnRIGHT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("RIGHT", args, 1, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	runes := []rune(v.String())
	n := 1
	if len(args) == 2 {
		nv := ctx.eval(args[1])
		if nv.IsError() {
			return nv
		}
		num, ok := nv.Number()
		if !ok {
			return ErrorVal(ErrValue)
		}
		n = int(num)
	}
	if n < 0 {
		return ErrorVal(ErrValue)
	}
	if n > len(runes) {
		n = len(runes)
	}
	return StringVal(string(runes[len(runes)-n:]))
}

func fnMID(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("MID", args, 3, 3); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	runes := []rune(vals[0].String())
	startNum, ok := vals[1].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	numChars, ok := vals[2].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	if startNum < 1 || numChars < 0 {
		return ErrorVal(errValue("MID: the start must be at least 1 and the length not negative"))
	}
	start := int(startNum) - 1 // Excel 1-based
	if start >= len(runes) {
		return StringVal("")
	}
	end := start + int(numChars)
	if end > len(runes) {
		end = len(runes)
	}
	return StringVal(string(runes[start:end]))
}

func fnUPPER(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("UPPER", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	return StringVal(strings.ToUpper(v.String()))
}

func fnLOWER(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("LOWER", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	return StringVal(strings.ToLower(v.String()))
}

func fnTRIM(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("TRIM", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	// Excel TRIM removes leading/trailing and collapses internal runs
	words := strings.Fields(v.String())
	return StringVal(strings.Join(words, " "))
}

func fnTEXT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("TEXT", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	n, ok := vals[0].Number()
	fmtStr := vals[1].String()
	if !ok {
		return StringVal(vals[0].String())
	}
	if decimals, ok := fixedFormat(fmtStr); ok {
		return StringVal(strconv.FormatFloat(decimalRound(n, float64(decimals), roundHalfAway), 'f', decimals, 64))
	}
	if strings.Contains(strings.ToUpper(fmtStr), "YYYY") {
		return StringVal(formatDate(serialToTime(n), fmtStr))
	}
	return StringVal(numberText15(n))
}

// fnVALUE is a text's number, as Excel's VALUE: "2027" → 2027, " 1,234.5 "
// → 1234.5, "5%" → 0.05; a number is itself, a blank 0; a text that is no
// number is #VALUE!. A number formula reads a text metric through it — the
// year a planning-year text names, a count a pick-list's code carries —
// where text read as a number is 0 (2026-11-16).
func fnVALUE(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("VALUE", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	switch v.Kind() {
	case KindError:
		return v
	case KindNumber, KindBool, KindBlank:
		n, _ := v.Number()
		return NumberVal(n)
	case KindString:
	}
	raw := strings.TrimSpace(v.String())
	if raw == "" {
		return NumberVal(0)
	}
	pct := strings.HasSuffix(raw, "%")
	clean := strings.ReplaceAll(strings.TrimSpace(strings.TrimSuffix(raw, "%")), ",", "")
	clean = strings.ReplaceAll(clean, " ", "")
	n, err := strconv.ParseFloat(clean, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return ErrorVal(errValue(fmt.Sprintf("VALUE: %q is not a number", raw)))
	}
	if pct {
		n /= 100
	}
	return NumberVal(n)
}

// fixedFormat recognises the number formats TEXT supports: "0" or "#" (no
// decimals) and "0." or "#." followed by one or more 0s (that many
// decimals).
func fixedFormat(f string) (int, bool) {
	if f == "" || (f[0] != '0' && f[0] != '#') {
		return 0, false
	}
	if len(f) == 1 {
		return 0, true
	}
	if f[1] != '.' || len(f) == 2 {
		return 0, false
	}
	for _, r := range f[2:] {
		if r != '0' {
			return 0, false
		}
	}
	return len(f) - 2, true
}

// formatDate replaces yyyy, mm and dd (any case) in layout with the year,
// month and day of t; every other character is kept.
func formatDate(t time.Time, layout string) string {
	var sb strings.Builder
	for i := 0; i < len(layout); {
		switch {
		case i+4 <= len(layout) && strings.EqualFold(layout[i:i+4], "yyyy"):
			fmt.Fprintf(&sb, "%04d", t.Year())
			i += 4
		case i+2 <= len(layout) && strings.EqualFold(layout[i:i+2], "mm"):
			fmt.Fprintf(&sb, "%02d", int(t.Month()))
			i += 2
		case i+2 <= len(layout) && strings.EqualFold(layout[i:i+2], "dd"):
			fmt.Fprintf(&sb, "%02d", t.Day())
			i += 2
		default:
			sb.WriteByte(layout[i])
			i++
		}
	}
	return sb.String()
}

func fnSUBSTITUTE(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("SUBSTITUTE", args, 3, 4); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	text := vals[0].String()
	oldText := vals[1].String()
	newText := vals[2].String()
	if len(args) == 4 {
		// Replace only the nth occurrence
		nthNum, ok := vals[3].Number()
		if !ok || nthNum < 1 {
			return ErrorVal(errValue("SUBSTITUTE: the instance must be a number of at least 1"))
		}
		if oldText == "" {
			return StringVal(text)
		}
		nth := int(nthNum)
		count := 0
		idx := 0
		var sb strings.Builder
		for {
			i := strings.Index(text[idx:], oldText)
			if i < 0 {
				sb.WriteString(text[idx:])
				break
			}
			count++
			if count == nth {
				sb.WriteString(text[idx : idx+i])
				sb.WriteString(newText)
				idx += i + len(oldText)
			} else {
				sb.WriteString(text[idx : idx+i+len(oldText)])
				idx += i + len(oldText)
			}
		}
		return StringVal(sb.String())
	}
	if oldText == "" {
		return StringVal(text) // as in Excel: nothing to find, nothing replaced
	}
	return StringVal(strings.ReplaceAll(text, oldText, newText))
}

// ── Date ─────────────────────────────────────────────────────────────────────

// Excel serial date: Jan 1 1900 = 1 (with the 1900 leap year bug baked in)
var excelEpoch = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)

func timeToSerial(t time.Time) float64 {
	days := t.Sub(excelEpoch).Hours() / 24
	return days
}

func serialToTime(serial float64) time.Time {
	return excelEpoch.Add(time.Duration(serial * 24 * float64(time.Hour)))
}

// SerialDate writes a date-format cell's serial as its ISO date
// (2014-11-24), the form DateSerial reads back.
func SerialDate(serial float64) string {
	return serialToTime(serial).UTC().Format("2006-01-02")
}

// DateSerial reads an ISO date (2014-11-24) as the serial number DATE()
// gives, what a date-format cell stores.
func DateSerial(iso string) (float64, bool) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(iso))
	if err != nil {
		return 0, false
	}
	return timeToSerial(t), true
}

func fnTODAY(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("TODAY", args, 0, 0); ferr != nil {
		return ErrorVal(ferr)
	}
	t := time.Now().UTC().Truncate(24 * time.Hour)
	return NumberVal(timeToSerial(t))
}

func fnDATE(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("DATE", args, 3, 3); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	y, ok1 := vals[0].Number()
	m, ok2 := vals[1].Number()
	d, ok3 := vals[2].Number()
	if !ok1 || !ok2 || !ok3 {
		return ErrorVal(ErrValue)
	}
	t := time.Date(int(y), time.Month(int(m)), int(d), 0, 0, 0, 0, time.UTC)
	return NumberVal(timeToSerial(t))
}

func fnYEAR(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("YEAR", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(float64(serialToTime(n).Year()))
}

func fnMONTH(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("MONTH", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(float64(serialToTime(n).Month()))
}

func fnDAY(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("DAY", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	if v.IsError() {
		return v
	}
	n, ok := v.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	return NumberVal(float64(serialToTime(n).Day()))
}

func fnDAYS(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("DAYS", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	end, ok1 := vals[0].Number()
	start, ok2 := vals[1].Number()
	if !ok1 || !ok2 {
		return ErrorVal(ErrValue)
	}
	return NumberVal(end - start)
}

func fnEDATE(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("EDATE", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	serial, ok1 := vals[0].Number()
	months, ok2 := vals[1].Number()
	if !ok1 || !ok2 {
		return ErrorVal(ErrValue)
	}
	t := serialToTime(serial)
	target := time.Date(t.Year(), t.Month()+time.Month(int(months)), 1, 0, 0, 0, 0, time.UTC)
	day := t.Day()
	if last := target.AddDate(0, 1, -1).Day(); day > last {
		day = last // Jan 31 + 1 month is Feb 28, as in Excel
	}
	return NumberVal(timeToSerial(time.Date(target.Year(), target.Month(), day, 0, 0, 0, 0, time.UTC)))
}

func fnEOMONTH(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("EOMONTH", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	serial, ok1 := vals[0].Number()
	months, ok2 := vals[1].Number()
	if !ok1 || !ok2 {
		return ErrorVal(ErrValue)
	}
	t := serialToTime(serial)
	// From the first of the month, so a 31st never overflows into the month
	// after: the first of the month after the target, less one day.
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return NumberVal(timeToSerial(first.AddDate(0, int(months)+1, -1)))
}

// fnDAYSINMONTH implements DAYSINMONTH(year, month): the number of days in
// that calendar month. Year and month truncate to whole numbers like DATE;
// a month outside 1-12 is #NUM!.
func fnDAYSINMONTH(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("DAYSINMONTH", args, 2, 2); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	y, ok1 := vals[0].Number()
	m, ok2 := vals[1].Number()
	if !ok1 || !ok2 {
		return ErrorVal(ErrValue)
	}
	month := int(m)
	if month < 1 || month > 12 {
		return ErrorVal(&FormulaError{Code: ErrNum.Code, Message: fmt.Sprintf("DAYSINMONTH: month must be 1-12, got %v", m)})
	}
	return NumberVal(float64(time.Date(int(y), time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()))
}

// fnDAYSINYEAR implements DAYSINYEAR(year): 366 in a leap year, else 365.
func fnDAYSINYEAR(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("DAYSINYEAR", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	vals, errv := ctx.evalArgs(args)
	if errv.IsError() {
		return errv
	}
	y, ok := vals[0].Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	year := int(y)
	if time.Date(year, time.December, 31, 0, 0, 0, 0, time.UTC).YearDay() == 366 {
		return NumberVal(366)
	}
	return NumberVal(365)
}

// ── Excel parity added 2026-11-20 (a 13-week cash workbook: weeks start on
// Monday, G - WEEKDAY(G, 2) + 1; a missing input shows NA(); a scenario
// number picks a driver with CHOOSE) ──────────────────────────────────────

// fnISNUMBER is TRUE for a number (a date is one); a blank, a text, a
// boolean and an error are not — as Excel.
func fnISNUMBER(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ISNUMBER", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.evalOperand(args[0])
	return BoolVal(!v.IsError() && !v.IsBlank() && v.Kind() == KindNumber)
}

// fnISTEXT is TRUE for a text (an empty text too, as Excel).
func fnISTEXT(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ISTEXT", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.evalOperand(args[0])
	return BoolVal(!v.IsError() && !v.IsBlank() && v.Kind() == KindString)
}

// fnISERROR is TRUE for any error value.
func fnISERROR(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ISERROR", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	return BoolVal(ctx.eval(args[0]).IsError())
}

// fnISNA is TRUE for #N/A only.
func fnISNA(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("ISNA", args, 1, 1); ferr != nil {
		return ErrorVal(ferr)
	}
	v := ctx.eval(args[0])
	return BoolVal(v.IsError() && v.err.Code == ErrNA.Code)
}

// fnNA is the #N/A error, as Excel's NA(): it propagates through what reads
// it and IFNA / ISNA catch it. For a cell that should hold no value, write
// "" (IF(c, x, "")): a blank, left out of totals.
func fnNA(ctx *EvalContext, args []Node) Value {
	if ferr := requireArgCount("NA", args, 0, 0); ferr != nil {
		return ErrorVal(ferr)
	}
	return ErrorVal(ErrNA)
}

// fnCHOOSE implements CHOOSE(index, value1, value2, …): the index-th value
// (index truncated to a whole number), only that one evaluated; an index
// below 1 or past the values is #VALUE!, as Excel.
func fnCHOOSE(ctx *EvalContext, args []Node) Value {
	if len(args) < 2 {
		return ErrorVal(errValue("CHOOSE: requires an index and at least one value"))
	}
	idx := ctx.eval(args[0])
	if idx.IsError() {
		return idx
	}
	n, ok := idx.Number()
	if !ok {
		return ErrorVal(ErrValue)
	}
	i := int(math.Floor(n))
	if i < 1 || i >= len(args) {
		return ErrorVal(&FormulaError{Code: ErrValue.Code, Message: fmt.Sprintf("CHOOSE: index %v is outside 1-%d", n, len(args)-1)})
	}
	return ctx.evalOperand(args[i])
}

// weekdayStart maps WEEKDAY's return_type to the day numbered 1 and whether
// numbering starts at 0 (type 3: Monday = 0). Excel's types: 1 (Sunday = 1,
// the default), 2 (Monday = 1), 3 (Monday = 0), 11–17 (Monday … Sunday = 1).
func weekdayStart(t int) (first time.Weekday, zero bool, ok bool) {
	switch {
	case t == 1:
		return time.Sunday, false, true
	case t == 2:
		return time.Monday, false, true
	case t == 3:
		return time.Monday, true, true
	case t >= 11 && t <= 17:
		return time.Weekday((t - 10) % 7), false, true
	}
	return 0, false, false
}

func dateArgs(ctx *EvalContext, name string, args []Node, minN, maxN int, def float64) (serial float64, kind int, errv Value, ok bool) {
	if ferr := requireArgCount(name, args, minN, maxN); ferr != nil {
		return 0, 0, ErrorVal(ferr), false
	}
	vals, e := ctx.evalArgs(args)
	if e.IsError() {
		return 0, 0, e, false
	}
	s, ok1 := vals[0].Number()
	k := def
	ok2 := true
	if len(vals) > 1 {
		k, ok2 = vals[1].Number()
	}
	if !ok1 || !ok2 {
		return 0, 0, ErrorVal(ErrValue), false
	}
	return s, int(k), Value{}, true
}

// fnWEEKDAY implements WEEKDAY(date[, return_type]).
func fnWEEKDAY(ctx *EvalContext, args []Node) Value {
	serial, kind, errv, ok := dateArgs(ctx, "WEEKDAY", args, 1, 2, 1)
	if !ok {
		return errv
	}
	first, zero, ok := weekdayStart(kind)
	if !ok {
		return ErrorVal(&FormulaError{Code: ErrNum.Code, Message: fmt.Sprintf("WEEKDAY: return type %d is not 1, 2, 3 or 11-17", kind)})
	}
	n := (int(serialToTime(serial).Weekday()) - int(first) + 7) % 7
	if !zero {
		n++
	}
	return NumberVal(float64(n))
}

// fnWEEKNUM implements WEEKNUM(date[, return_type]): the week of the year,
// week 1 holding 1 January and weeks starting on the type's day (1 Sunday,
// the default; 2 Monday; 11–17 Monday … Sunday); type 21 is the ISO week.
func fnWEEKNUM(ctx *EvalContext, args []Node) Value {
	serial, kind, errv, ok := dateArgs(ctx, "WEEKNUM", args, 1, 2, 1)
	if !ok {
		return errv
	}
	t := serialToTime(serial)
	if kind == 21 {
		_, w := t.ISOWeek()
		return NumberVal(float64(w))
	}
	var first time.Weekday
	switch {
	case kind == 1:
		first = time.Sunday
	case kind == 2:
		first = time.Monday
	case kind >= 11 && kind <= 17:
		first = time.Weekday((kind - 10) % 7)
	default:
		return ErrorVal(&FormulaError{Code: ErrNum.Code, Message: fmt.Sprintf("WEEKNUM: return type %d is not 1, 2, 11-17 or 21", kind)})
	}
	jan1 := time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	offset := (int(jan1.Weekday()) - int(first) + 7) % 7
	return NumberVal(float64((t.YearDay()-1+offset)/7 + 1))
}

// fnISOWEEKNUM implements ISOWEEKNUM(date): the ISO 8601 week (Monday
// weeks; week 1 holds the year's first Thursday).
func fnISOWEEKNUM(ctx *EvalContext, args []Node) Value {
	serial, _, errv, ok := dateArgs(ctx, "ISOWEEKNUM", args, 1, 1, 0)
	if !ok {
		return errv
	}
	_, w := serialToTime(serial).ISOWeek()
	return NumberVal(float64(w))
}
