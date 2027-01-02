package advisorfig

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// Calculate evaluates an arithmetic expression: numbers, + - * / ^,
// parentheses, and round(x[, digits]), abs, min, max, sum, avg and
// pct_change(from, to) (the change in percent). It is the Advisor's calculate
// tool, so a figure worked out from results is a result as well.
func Calculate(expr string) (float64, error) {
	if len(expr) > 2000 {
		return 0, errors.New("the expression is longer than 2,000 characters")
	}
	p := &parser{src: expr}
	p.next()
	v, err := p.expr(0)
	if err != nil {
		return 0, err
	}
	if p.tok != "" {
		return 0, fmt.Errorf("unexpected %q", p.tok)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("the result is not a number (a division by zero?)")
	}
	return v, nil
}

type parser struct {
	src   string
	pos   int
	tok   string
	depth int
}

func (p *parser) next() {
	for p.pos < len(p.src) && unicode.IsSpace(rune(p.src[p.pos])) {
		p.pos++
	}
	if p.pos >= len(p.src) {
		p.tok = ""
		return
	}
	c := p.src[p.pos]
	switch {
	case c >= '0' && c <= '9' || c == '.':
		start := p.pos
		for p.pos < len(p.src) && (p.src[p.pos] >= '0' && p.src[p.pos] <= '9' || p.src[p.pos] == '.' ||
			p.src[p.pos] == 'e' || p.src[p.pos] == 'E' ||
			(p.src[p.pos] == '-' || p.src[p.pos] == '+') && (p.src[p.pos-1] == 'e' || p.src[p.pos-1] == 'E')) {
			p.pos++
		}
		p.tok = p.src[start:p.pos]
	case unicode.IsLetter(rune(c)) || c == '_':
		start := p.pos
		for p.pos < len(p.src) && (unicode.IsLetter(rune(p.src[p.pos])) || p.src[p.pos] == '_' || p.src[p.pos] >= '0' && p.src[p.pos] <= '9') {
			p.pos++
		}
		p.tok = strings.ToLower(p.src[start:p.pos])
	default:
		p.tok = string(c)
		p.pos++
	}
}

// expr parses operators of at least the given precedence.
func (p *parser) expr(minPrec int) (float64, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > 200 {
		return 0, errors.New("the expression is nested too deeply")
	}
	left, err := p.unary()
	if err != nil {
		return 0, err
	}
	for {
		op := p.tok
		prec, ok := map[string]int{"+": 1, "-": 1, "*": 2, "/": 2, "^": 3}[op]
		if !ok || prec < minPrec {
			return left, nil
		}
		p.next()
		next := prec + 1
		if op == "^" {
			next = prec // right-associative
		}
		right, err := p.expr(next)
		if err != nil {
			return 0, err
		}
		switch op {
		case "+":
			left += right
		case "-":
			left -= right
		case "*":
			left *= right
		case "/":
			if right == 0 {
				return 0, errors.New("division by zero")
			}
			left /= right
		case "^":
			left = math.Pow(left, right)
		}
	}
}

func (p *parser) unary() (float64, error) {
	switch p.tok {
	case "-":
		p.next()
		v, err := p.unary()
		return -v, err
	case "+":
		p.next()
		return p.unary()
	}
	return p.primary()
}

func (p *parser) primary() (float64, error) {
	tok := p.tok
	switch {
	case tok == "":
		return 0, errors.New("the expression ends too early")
	case tok == "(":
		p.next()
		v, err := p.expr(0)
		if err != nil {
			return 0, err
		}
		if p.tok != ")" {
			return 0, errors.New("a ( is not closed")
		}
		p.next()
		return v, nil
	case tok[0] >= '0' && tok[0] <= '9' || tok[0] == '.':
		v, err := strconv.ParseFloat(tok, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number (write numbers without thousands separators)", tok)
		}
		p.next()
		return v, nil
	case unicode.IsLetter(rune(tok[0])):
		p.next()
		if p.tok != "(" {
			return 0, fmt.Errorf("%q is not a function here; use round, abs, min, max, sum, avg or pct_change", tok)
		}
		p.next()
		var args []float64
		for p.tok != ")" {
			v, err := p.expr(0)
			if err != nil {
				return 0, err
			}
			args = append(args, v)
			if p.tok == "," {
				p.next()
				continue
			}
			if p.tok != ")" {
				return 0, fmt.Errorf("expected , or ) after an argument of %s", tok)
			}
		}
		p.next()
		return call(tok, args)
	}
	return 0, fmt.Errorf("unexpected %q", tok)
}

func call(name string, args []float64) (float64, error) {
	need := func(n int) error {
		if len(args) != n {
			return fmt.Errorf("%s takes %d argument(s)", name, n)
		}
		return nil
	}
	switch name {
	case "abs":
		if err := need(1); err != nil {
			return 0, err
		}
		return math.Abs(args[0]), nil
	case "round":
		if len(args) == 1 {
			return math.Round(args[0]), nil
		}
		if err := need(2); err != nil {
			return 0, err
		}
		f := math.Pow(10, math.Round(args[1]))
		return math.Round(args[0]*f) / f, nil
	case "min", "max", "sum", "avg":
		if len(args) == 0 {
			return 0, fmt.Errorf("%s needs at least one argument", name)
		}
		out := args[0]
		total := 0.0
		for _, a := range args {
			total += a
			switch name {
			case "min":
				out = math.Min(out, a)
			case "max":
				out = math.Max(out, a)
			}
		}
		switch name {
		case "sum":
			return total, nil
		case "avg":
			return total / float64(len(args)), nil
		}
		return out, nil
	case "pct_change":
		if err := need(2); err != nil {
			return 0, err
		}
		if args[0] == 0 {
			return 0, errors.New("pct_change from zero is not defined")
		}
		return (args[1] - args[0]) / math.Abs(args[0]) * 100, nil
	}
	return 0, fmt.Errorf("%q is not a function; use round, abs, min, max, sum, avg or pct_change", name)
}
