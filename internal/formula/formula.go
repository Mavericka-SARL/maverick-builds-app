// Package formula provides an Excel-compatible formula parser and evaluator
// for use in Metric formulas and Form field formulas.
package formula

import (
	"strings"
	"sync"
	"sync/atomic"
)

// Parse parses a formula string into an AST node.
// The leading "=" and legacy {name} references are normalised automatically.
func Parse(text string) (Node, error) {
	return parse(text)
}

// Eval evaluates a formula string with the given variable map.
// Variable names are matched case-insensitively.
// Returns a Value; callers should check Value.IsError() before using the result.
func Eval(text string, vars map[string]Value) (Value, error) {
	node, err := parseShared(text)
	if err != nil {
		return ErrorVal(ErrValue), err
	}
	ctx := &EvalContext{Vars: upperKeys(vars)}
	return ctx.safeEval(node), nil
}

// EvalWithContext evaluates a formula using the provided EvalContext.
// Variable keys in ctx.Vars are matched case-insensitively.
func EvalWithContext(text string, ctx *EvalContext) (Value, error) {
	node, err := parseShared(text)
	if err != nil {
		return ErrorVal(ErrValue), err
	}
	if ctx != nil && ctx.Vars != nil {
		// A copy of the whole context, so a field is never left behind: naming
		// the fields here lost Blank, and ISBLANK answered FALSE on an empty
		// cell in every filtered read and chart.
		upper := *ctx
		upper.Vars = upperKeys(ctx.Vars)
		ctx = &upper
	}
	return ctx.safeEvalResult(node), nil
}

// EvalNumber is a convenience wrapper that returns a float64 result.
// It preserves backward compatibility with the old arithmetic-only evaluator.
// If the result is not a number or is an error, it returns 0 and an error.
func EvalNumber(text string, vars map[string]float64) (float64, error) {
	valMap := make(map[string]Value, len(vars))
	for k, v := range vars {
		valMap[k] = NumberVal(v)
	}
	result, err := Eval(text, valMap)
	if err != nil {
		return 0, err
	}
	if result.IsError() {
		return 0, result.Err()
	}
	n, ok := result.Number()
	if !ok {
		return 0, errValue("formula did not produce a number")
	}
	return n, nil
}

// ExtractRefs returns the list of identifiers referenced in the formula.
func ExtractRefs(text string) ([]string, error) {
	return ExtractIdents(text)
}

// Normalise returns the formula with the leading "=" stripped and whitespace trimmed.
func Normalise(text string) string {
	return strings.TrimPrefix(strings.TrimSpace(text), "=")
}

func upperKeys(m map[string]Value) map[string]Value {
	if m == nil {
		return nil
	}
	out := make(map[string]Value, len(m))
	for k, v := range m {
		out[strings.ToUpper(k)] = v
	}
	return out
}

// parsed holds parse's answer per formula text for evaluation. A grid read,
// a chart or a recalculation evaluates the same metric formulas at every
// cell, and parsing each again there took a tenth to a fifth of a gateway's
// CPU on the Playground (2026-11-18). Nothing changes a tree once parsed, so
// evaluations on any goroutine share it; Parse still returns a tree of the
// caller's own. Formula texts change with every edit in every tenant, so the
// cache is emptied when it reaches maxParsed rather than growing for ever.
var (
	parsed      sync.Map // formula text → parsedFormula
	parsedCount atomic.Int64
)

const maxParsed = 20000

type parsedFormula struct {
	node Node
	err  error
}

// parseShared is parse through the parsed cache.
func parseShared(text string) (Node, error) {
	if p, ok := parsed.Load(text); ok {
		f := p.(parsedFormula)
		return f.node, f.err
	}
	node, err := parse(text)
	if _, loaded := parsed.LoadOrStore(text, parsedFormula{node: node, err: err}); !loaded {
		if parsedCount.Add(1) > maxParsed {
			parsed.Clear()
			parsedCount.Store(0)
		}
	}
	return node, err
}
