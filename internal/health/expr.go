package health

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// Expr is a compiled alert expression.
type Expr struct {
	src  string
	root node
}

// Resolver looks up a variable value.
type Resolver func(name string) (float64, bool)

type node interface {
	eval(r Resolver) (float64, error)
}

type numNode float64
type varNode string
type unaryNode struct {
	op string
	x  node
}
type binNode struct {
	op   string
	l, r node
}
type ternNode struct{ c, a, b node }
type callNode struct {
	fn   string
	args []node
}

// ErrUnknownVar is returned when a variable cannot be resolved.
type ErrUnknownVar string

func (e ErrUnknownVar) Error() string { return "unknown variable $" + string(e) }

func (n numNode) eval(Resolver) (float64, error) { return float64(n), nil }
func (n varNode) eval(r Resolver) (float64, error) {
	if v, ok := r(string(n)); ok {
		return v, nil
	}
	return math.NaN(), ErrUnknownVar(n)
}
func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
func (n unaryNode) eval(r Resolver) (float64, error) {
	v, err := n.x.eval(r)
	if err != nil {
		return v, err
	}
	switch n.op {
	case "-":
		return -v, nil
	case "!":
		return b2f(v == 0), nil
	}
	return v, nil
}
func (n binNode) eval(r Resolver) (float64, error) {
	l, err := n.l.eval(r)
	if err != nil {
		return l, err
	}
	// short-circuit logic
	if n.op == "&&" && l == 0 {
		return 0, nil
	}
	if n.op == "||" && l != 0 && !math.IsNaN(l) {
		return 1, nil
	}
	rv, err := n.r.eval(r)
	if err != nil {
		return rv, err
	}
	switch n.op {
	case "+":
		return l + rv, nil
	case "-":
		return l - rv, nil
	case "*":
		return l * rv, nil
	case "/":
		if rv == 0 {
			return math.Inf(int(math.Copysign(1, l))), nil
		}
		return l / rv, nil
	case "%":
		return math.Mod(l, rv), nil
	case "<":
		return b2f(l < rv), nil
	case ">":
		return b2f(l > rv), nil
	case "<=":
		return b2f(l <= rv), nil
	case ">=":
		return b2f(l >= rv), nil
	case "==":
		return b2f(equal(l, rv)), nil
	case "!=":
		return b2f(!equal(l, rv)), nil
	case "&&":
		return b2f(rv != 0 && !math.IsNaN(rv)), nil
	case "||":
		return b2f(rv != 0 && !math.IsNaN(rv)), nil
	}
	return math.NaN(), fmt.Errorf("bad operator %s", n.op)
}

// equal compares like Netdata: nan equals nan and inf equals inf, so
// "$this == nan" works.
func equal(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	return a == b
}

func (n ternNode) eval(r Resolver) (float64, error) {
	c, err := n.c.eval(r)
	if err != nil {
		return c, err
	}
	if c != 0 && !math.IsNaN(c) {
		return n.a.eval(r)
	}
	return n.b.eval(r)
}
func (n callNode) eval(r Resolver) (float64, error) {
	vals := make([]float64, len(n.args))
	for i, a := range n.args {
		v, err := a.eval(r)
		if err != nil {
			return v, err
		}
		vals[i] = v
	}
	need := func(k int) error {
		if len(vals) != k {
			return fmt.Errorf("%s() takes %d argument(s)", n.fn, k)
		}
		return nil
	}
	switch n.fn {
	case "abs":
		if err := need(1); err != nil {
			return 0, err
		}
		return math.Abs(vals[0]), nil
	case "min", "max":
		if len(vals) == 0 {
			return math.NaN(), fmt.Errorf("%s() needs arguments", n.fn)
		}
		out := vals[0]
		for _, v := range vals[1:] {
			if (n.fn == "min" && v < out) || (n.fn == "max" && v > out) {
				out = v
			}
		}
		return out, nil
	case "isnan":
		if err := need(1); err != nil {
			return 0, err
		}
		return b2f(math.IsNaN(vals[0])), nil
	case "isinf":
		if err := need(1); err != nil {
			return 0, err
		}
		return b2f(math.IsInf(vals[0], 0)), nil
	case "round":
		if err := need(1); err != nil {
			return 0, err
		}
		return math.Round(vals[0]), nil
	}
	return math.NaN(), fmt.Errorf("unknown function %s()", n.fn)
}

// ---- parser ----

type parser struct {
	s   string
	pos int
}

// Compile parses an expression.
func Compile(src string) (*Expr, error) {
	p := &parser{s: src}
	n, err := p.ternary()
	if err != nil {
		return nil, err
	}
	p.skip()
	if p.pos < len(p.s) {
		return nil, fmt.Errorf("unexpected %q at position %d", p.s[p.pos:], p.pos)
	}
	return &Expr{src: src, root: n}, nil
}

// MustCompile panics on error.
func MustCompile(src string) *Expr {
	e, err := Compile(src)
	if err != nil {
		panic(err)
	}
	return e
}

// Eval evaluates the expression.
func (e *Expr) Eval(r Resolver) (float64, error) { return e.root.eval(r) }

// String returns the source.
func (e *Expr) String() string { return e.src }

func (p *parser) skip() {
	for p.pos < len(p.s) && unicode.IsSpace(rune(p.s[p.pos])) {
		p.pos++
	}
}

func (p *parser) peekWord(words ...string) string {
	p.skip()
	for _, w := range words {
		if strings.HasPrefix(p.s[p.pos:], w) {
			// keyword operators must be followed by a non-identifier char
			if isIdent(w[0]) {
				end := p.pos + len(w)
				if end < len(p.s) && isIdent(p.s[end]) {
					continue
				}
			}
			return w
		}
	}
	return ""
}

func isIdent(c byte) bool {
	return c == '_' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func (p *parser) accept(words ...string) string {
	if w := p.peekWord(words...); w != "" {
		p.pos += len(w)
		return w
	}
	return ""
}

func (p *parser) ternary() (node, error) {
	c, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.accept("?") != "" {
		a, err := p.ternary()
		if err != nil {
			return nil, err
		}
		if p.accept(":") == "" {
			return nil, fmt.Errorf("expected ':' at position %d", p.pos)
		}
		b, err := p.ternary()
		if err != nil {
			return nil, err
		}
		return ternNode{c, a, b}, nil
	}
	return c, nil
}

func (p *parser) or() (node, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.accept("||", "OR", "or") != "" {
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		l = binNode{"||", l, r}
	}
	return l, nil
}

func (p *parser) and() (node, error) {
	l, err := p.not()
	if err != nil {
		return nil, err
	}
	for p.accept("&&", "AND", "and") != "" {
		r, err := p.not()
		if err != nil {
			return nil, err
		}
		l = binNode{"&&", l, r}
	}
	return l, nil
}

func (p *parser) not() (node, error) {
	if p.peekWord("!=") == "" && p.accept("!", "NOT", "not") != "" {
		x, err := p.not()
		if err != nil {
			return nil, err
		}
		return unaryNode{"!", x}, nil
	}
	return p.cmp()
}

func (p *parser) cmp() (node, error) {
	l, err := p.add()
	if err != nil {
		return nil, err
	}
	if op := p.accept("<=", ">=", "==", "!=", "<>", "<", ">", "="); op != "" {
		r, err := p.add()
		if err != nil {
			return nil, err
		}
		switch op {
		case "<>":
			op = "!="
		case "=":
			op = "=="
		}
		return binNode{op, l, r}, nil
	}
	return l, nil
}

func (p *parser) add() (node, error) {
	l, err := p.mul()
	if err != nil {
		return nil, err
	}
	for {
		op := p.accept("+", "-")
		if op == "" {
			return l, nil
		}
		r, err := p.mul()
		if err != nil {
			return nil, err
		}
		l = binNode{op, l, r}
	}
}

func (p *parser) mul() (node, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	for {
		op := p.accept("*", "/", "%")
		if op == "" {
			return l, nil
		}
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		l = binNode{op, l, r}
	}
}

func (p *parser) unary() (node, error) {
	if op := p.accept("-", "+"); op != "" {
		x, err := p.unary()
		if err != nil {
			return nil, err
		}
		if op == "-" {
			return unaryNode{"-", x}, nil
		}
		return x, nil
	}
	if p.peekWord("!=") == "" && p.accept("!") != "" {
		x, err := p.unary()
		if err != nil {
			return nil, err
		}
		return unaryNode{"!", x}, nil
	}
	return p.primary()
}

func (p *parser) primary() (node, error) {
	p.skip()
	if p.pos >= len(p.s) {
		return nil, fmt.Errorf("unexpected end of expression")
	}
	c := p.s[p.pos]
	switch {
	case c == '(':
		p.pos++
		n, err := p.ternary()
		if err != nil {
			return nil, err
		}
		if p.accept(")") == "" {
			return nil, fmt.Errorf("expected ')' at position %d", p.pos)
		}
		return n, nil
	case c == '$':
		p.pos++
		if p.pos < len(p.s) && p.s[p.pos] == '{' {
			end := strings.IndexByte(p.s[p.pos:], '}')
			if end < 0 {
				return nil, fmt.Errorf("unterminated ${")
			}
			name := p.s[p.pos+1 : p.pos+end]
			p.pos += end + 1
			return varNode(name), nil
		}
		start := p.pos
		for p.pos < len(p.s) && isIdent(p.s[p.pos]) {
			p.pos++
		}
		if start == p.pos {
			return nil, fmt.Errorf("empty variable name at position %d", start)
		}
		return varNode(p.s[start:p.pos]), nil
	case c >= '0' && c <= '9' || c == '.':
		start := p.pos
		for p.pos < len(p.s) && (p.s[p.pos] >= '0' && p.s[p.pos] <= '9' || p.s[p.pos] == '.' || p.s[p.pos] == 'e' || p.s[p.pos] == 'E' ||
			((p.s[p.pos] == '-' || p.s[p.pos] == '+') && p.pos > start && (p.s[p.pos-1] == 'e' || p.s[p.pos-1] == 'E'))) {
			p.pos++
		}
		v, err := strconv.ParseFloat(p.s[start:p.pos], 64)
		if err != nil {
			return nil, fmt.Errorf("bad number %q", p.s[start:p.pos])
		}
		return numNode(v), nil
	case isIdent(c):
		start := p.pos
		for p.pos < len(p.s) && isIdent(p.s[p.pos]) {
			p.pos++
		}
		word := strings.ToLower(p.s[start:p.pos])
		switch word {
		case "nan":
			return numNode(math.NaN()), nil
		case "inf":
			return numNode(math.Inf(1)), nil
		}
		if p.accept("(") != "" {
			var args []node
			if p.accept(")") == "" {
				for {
					a, err := p.ternary()
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					if p.accept(",") != "" {
						continue
					}
					if p.accept(")") == "" {
						return nil, fmt.Errorf("expected ')' after arguments")
					}
					break
				}
			}
			return callNode{word, args}, nil
		}
		// bare identifiers are treated as variables for convenience
		return varNode(p.s[start:p.pos]), nil
	}
	return nil, fmt.Errorf("unexpected %q at position %d", string(c), p.pos)
}
