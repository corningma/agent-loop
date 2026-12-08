package expr

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// ---------------------------------------------------------------------------
// lexer
// ---------------------------------------------------------------------------

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokIdent
	tokString
	tokNumber
	tokOp    // == != < > <= >= && || ! ? : . [ ] ( ) ,
	tokPunct //
)

type token struct {
	kind tokenKind
	text string
	pos  int
	num  float64
}

func (t token) String() string {
	if t.kind == tokEOF {
		return "end of expression"
	}
	return fmt.Sprintf("%q at offset %d", t.text, t.pos)
}

// lex turns src into tokens. It never fails silently: an unterminated string or
// an illegal character is an error, because a silently-skipped token produces a
// condition that is subtly wrong rather than noisy.
func lex(src string) ([]token, error) {
	var out []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '#' || (c == '/' && i+1 < len(src) && src[i+1] == '/'):
			// comment to end of line
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '"' || c == '\'':
			quote := c
			start := i
			i++
			var sb strings.Builder
			closed := false
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					esc := src[i+1]
					switch esc {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					case '\\', '"', '\'':
						sb.WriteByte(esc)
					default:
						sb.WriteByte(esc)
					}
					i += 2
					continue
				}
				if src[i] == quote {
					i++
					closed = true
					break
				}
				sb.WriteByte(src[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string starting at offset %d", start)
			}
			out = append(out, token{kind: tokString, text: sb.String(), pos: start})
		case c >= '0' && c <= '9':
			start := i
			for i < len(src) && (src[i] >= '0' && src[i] <= '9' || src[i] == '.') {
				i++
			}
			raw := src[start:i]
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid number %q at offset %d", raw, start)
			}
			out = append(out, token{kind: tokNumber, text: raw, pos: start, num: f})
		case isIdentStart(c):
			start := i
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			out = append(out, token{kind: tokIdent, text: src[start:i], pos: start})
		default:
			// multi-character operators first
			two := ""
			if i+1 < len(src) {
				two = src[i : i+2]
			}
			switch two {
			case "==", "!=", "<=", ">=", "&&", "||":
				out = append(out, token{kind: tokOp, text: two, pos: i})
				i += 2
				continue
			}
			switch c {
			case '<', '>', '!', '?', ':', '.', '[', ']', '(', ')', ',',
				'{', '}', '+', '-', '*', '/', '%':
				out = append(out, token{kind: tokOp, text: string(c), pos: i})
				i++
				continue
			}
			return nil, fmt.Errorf("unexpected character %q at offset %d", string(c), i)
		}
	}
	out = append(out, token{kind: tokEOF, pos: len(src)})
	return out, nil
}

func isIdentStart(c byte) bool {
	return c == '_' || unicode.IsLetter(rune(c))
}

func isIdentPart(c byte) bool {
	return c == '_' || unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c))
}

// ---------------------------------------------------------------------------
// parser (recursive descent)
// ---------------------------------------------------------------------------

type parser struct {
	toks []token
	i    int
}

func parseExpr(src string) (exprNode, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	n, err := p.parseTernary()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, fmt.Errorf("unexpected %s", p.peek())
	}
	return n, nil
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if p.i < len(p.toks)-1 {
		p.i++
	}
	return t
}

func (p *parser) acceptOp(ops ...string) (string, bool) {
	t := p.peek()
	if t.kind != tokOp {
		return "", false
	}
	for _, op := range ops {
		if t.text == op {
			p.next()
			return op, true
		}
	}
	return "", false
}

func (p *parser) parseTernary() (exprNode, error) {
	cond, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if _, ok := p.acceptOp("?"); !ok {
		return cond, nil
	}
	then, err := p.parseTernary()
	if err != nil {
		return nil, err
	}
	if _, ok := p.acceptOp(":"); !ok {
		return nil, fmt.Errorf("ternary needs ':' after the true branch")
	}
	other, err := p.parseTernary()
	if err != nil {
		return nil, err
	}
	return ternaryNode{cond: cond, then: then, other: other}, nil
}

func (p *parser) parseOr() (exprNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		if _, ok := p.acceptOp("||"); !ok {
			return left, nil
		}
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: "||", left: left, right: right}
	}
}

func (p *parser) parseAnd() (exprNode, error) {
	left, err := p.parseComparison()
	if err != nil {
		return nil, err
	}
	for {
		if _, ok := p.acceptOp("&&"); !ok {
			return left, nil
		}
		right, err := p.parseComparison()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: "&&", left: left, right: right}
	}
}

func (p *parser) parseComparison() (exprNode, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	op, ok := p.acceptOp("==", "!=", "<", ">", "<=", ">=")
	if !ok {
		return left, nil
	}
	right, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	return binaryNode{op: op, left: left, right: right}, nil
}

// parseAdditive handles + and -, left-associative.
//
// `+` is overloaded exactly like users expect: two numbers add, anything else
// concatenates as strings. That makes `"release/" + input.product` work without
// a separate concat operator.
func (p *parser) parseAdditive() (exprNode, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for {
		op, ok := p.acceptOp("+", "-")
		if !ok {
			return left, nil
		}
		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: op, left: left, right: right}
	}
}

// parseMultiplicative handles * / %, left-associative.
func (p *parser) parseMultiplicative() (exprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		op, ok := p.acceptOp("*", "/", "%")
		if !ok {
			return left, nil
		}
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: op, left: left, right: right}
	}
}

func (p *parser) parseUnary() (exprNode, error) {
	if op, ok := p.acceptOp("!", "-"); ok {
		sub, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return unaryNode{op: op, sub: sub}, nil
	}
	return p.parsePostfix()
}

func (p *parser) parsePostfix() (exprNode, error) {
	n, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch {
		case p.peek().kind == tokOp && p.peek().text == ".":
			p.next()
			t := p.next()
			if t.kind != tokIdent {
				return nil, fmt.Errorf("expected a field name after '.', got %s", t)
			}
			n = memberNode{recv: n, key: literalNode{v: t.text}}
		case p.peek().kind == tokOp && p.peek().text == "[":
			p.next()
			idx, err := p.parseTernary()
			if err != nil {
				return nil, err
			}
			if _, ok := p.acceptOp("]"); !ok {
				return nil, fmt.Errorf("expected ']' to close the index")
			}
			n = memberNode{recv: n, key: idx}
		case p.peek().kind == tokOp && p.peek().text == "(":
			// Function call: only a bare identifier may be called.
			id, ok := n.(identNode)
			if !ok {
				return nil, fmt.Errorf("only a function name may be called, not an expression")
			}
			p.next()
			var args []exprNode
			if p.peek().kind == tokOp && p.peek().text == ")" {
				p.next()
				n = callNode{name: id.name, args: args}
				continue
			}
			for {
				a, err := p.parseTernary()
				if err != nil {
					return nil, err
				}
				args = append(args, a)
				if _, ok := p.acceptOp(","); ok {
					continue
				}
				if _, ok := p.acceptOp(")"); ok {
					break
				}
				return nil, fmt.Errorf("expected ',' or ')' in argument list, got %s", p.peek())
			}
			n = callNode{name: id.name, args: args}
		default:
			return n, nil
		}
	}
}

func (p *parser) parsePrimary() (exprNode, error) {
	t := p.peek()
	switch t.kind {
	case tokString:
		p.next()
		return literalNode{v: t.text}, nil
	case tokNumber:
		p.next()
		if t.num == float64(int64(t.num)) {
			return literalNode{v: int(t.num)}, nil
		}
		return literalNode{v: t.num}, nil
	case tokIdent:
		p.next()
		switch t.text {
		case "true":
			return literalNode{v: true}, nil
		case "false":
			return literalNode{v: false}, nil
		case "null", "nil":
			return literalNode{v: nil}, nil
		}
		return identNode{name: t.text}, nil
	case tokOp:
		if t.text == "(" {
			p.next()
			n, err := p.parseTernary()
			if err != nil {
				return nil, err
			}
			if _, ok := p.acceptOp(")"); !ok {
				return nil, fmt.Errorf("expected ')' to close the group")
			}
			return n, nil
		}
		// Map literal: {value: "G1", label: "G1 高铁"}. Needed by choose.options,
		// whose natural form is a list of value/label objects.
		if t.text == "{" {
			p.next()
			if _, ok := p.acceptOp("}"); ok {
				return literalNode{v: map[string]any{}}, nil
			}
			keys := make([]string, 0, 4)
			vals := make([]exprNode, 0, 4)
			for {
				kt := p.next()
				// Keys may be bare identifiers or quoted strings.
				if kt.kind != tokIdent && kt.kind != tokString {
					return nil, fmt.Errorf("expected a key in map literal, got %s", kt)
				}
				if _, ok := p.acceptOp(":"); !ok {
					return nil, fmt.Errorf("expected ':' after key %q", kt.text)
				}
				v, err := p.parseTernary()
				if err != nil {
					return nil, err
				}
				keys = append(keys, kt.text)
				vals = append(vals, v)
				if _, ok := p.acceptOp(","); ok {
					if _, ok := p.acceptOp("}"); ok {
						break
					}
					continue
				}
				if _, ok := p.acceptOp("}"); ok {
					break
				}
				return nil, fmt.Errorf("expected ',' or '}' in map literal, got %s", p.peek())
			}
			return mapNode{keys: keys, vals: vals}, nil
		}
		// List literal: [a, b, c]. Needed by choose.options and map.items,
		// which naturally take an inline candidate list in YAML.
		if t.text == "[" {
			p.next()
			var items []exprNode
			if _, ok := p.acceptOp("]"); ok {
				return literalNode{v: []any{}}, nil
			}
			for {
				item, err := p.parseTernary()
				if err != nil {
					return nil, err
				}
				items = append(items, item)
				if _, ok := p.acceptOp(","); ok {
					// Allow a trailing comma before ].
					if _, ok := p.acceptOp("]"); ok {
						break
					}
					continue
				}
				if _, ok := p.acceptOp("]"); ok {
					break
				}
				return nil, fmt.Errorf("expected ',' or ']' in list literal, got %s", p.peek())
			}
			return listNode{items: items}, nil
		}
	}
	return nil, fmt.Errorf("unexpected %s", t)
}

// mapNode evaluates a literal map.
type mapNode struct {
	keys []string
	vals []exprNode
}

func (n mapNode) eval(scope ExprScope) (any, error) {
	out := make(map[string]any, len(n.keys))
	for i, k := range n.keys {
		v, err := n.vals[i].eval(scope)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// listNode evaluates a literal list, keeping the runtime shape []any so it
// flows into choose.options and map.items unchanged.
type listNode struct{ items []exprNode }

func (n listNode) eval(scope ExprScope) (any, error) {
	out := make([]any, 0, len(n.items))
	for _, item := range n.items {
		v, err := item.eval(scope)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// builtin functions (12, deliberately small)
// ---------------------------------------------------------------------------

type builtinFunc struct {
	// arity is exact when >= 0, or a minimum when negative (-min).
	arity int
	fn    func(args []any) (any, error)
}

var builtinFuncs = map[string]builtinFunc{
	"length": {1, func(a []any) (any, error) {
		switch v := a[0].(type) {
		case nil:
			return 0, nil
		case string:
			return len([]rune(v)), nil
		case []any:
			return len(v), nil
		case map[string]any:
			return len(v), nil
		}
		return nil, fmt.Errorf("length() needs a string, list or map, got %s", typeName(a[0]))
	}},
	"upper": {1, func(a []any) (any, error) { return strings.ToUpper(toString(a[0])), nil }},
	"lower": {1, func(a []any) (any, error) { return strings.ToLower(toString(a[0])), nil }},
	"trim":  {1, func(a []any) (any, error) { return strings.TrimSpace(toString(a[0])), nil }},
	"split": {2, func(a []any) (any, error) {
		parts := strings.Split(toString(a[0]), toString(a[1]))
		out := make([]any, len(parts))
		for i, p := range parts {
			out[i] = p
		}
		return out, nil
	}},
	"join": {-2, func(a []any) (any, error) {
		sep := toString(a[len(a)-1])
		items := a[:len(a)-1]
		var parts []string
		// join(list, sep) is the common form; accept it explicitly.
		if len(items) == 1 {
			if list, ok := items[0].([]any); ok {
				for _, e := range list {
					parts = append(parts, toString(e))
				}
				return strings.Join(parts, sep), nil
			}
		}
		for _, e := range items {
			parts = append(parts, toString(e))
		}
		return strings.Join(parts, sep), nil
	}},
	"contains": {2, func(a []any) (any, error) {
		switch v := a[0].(type) {
		case string:
			return strings.Contains(v, toString(a[1])), nil
		case []any:
			for _, e := range v {
				if equalValues(e, a[1]) {
					return true, nil
				}
			}
			return false, nil
		case map[string]any:
			_, ok := v[toString(a[1])]
			return ok, nil
		}
		return false, nil
	}},
	"keys": {1, func(a []any) (any, error) {
		m, ok := a[0].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("keys() needs a map, got %s", typeName(a[0]))
		}
		ks := make([]string, 0, len(m))
		for k := range m {
			ks = append(ks, k)
		}
		sortStrings(ks)
		out := make([]any, len(ks))
		for i, k := range ks {
			out[i] = k
		}
		return out, nil
	}},
	"values": {1, func(a []any) (any, error) {
		m, ok := a[0].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("values() needs a map, got %s", typeName(a[0]))
		}
		ks := make([]string, 0, len(m))
		for k := range m {
			ks = append(ks, k)
		}
		sortStrings(ks)
		out := make([]any, len(ks))
		for i, k := range ks {
			out[i] = m[k]
		}
		return out, nil
	}},
	"string": {1, func(a []any) (any, error) { return toString(a[0]), nil }},
	"int": {1, func(a []any) (any, error) {
		n, ok := toInt(a[0])
		if !ok {
			return nil, fmt.Errorf("int() cannot convert %s", typeName(a[0]))
		}
		return n, nil
	}},
	"bool": {1, func(a []any) (any, error) { return truthy(a[0]), nil }},
	"default": {2, func(a []any) (any, error) {
		// default(v, fallback): fallback when v is null or empty.
		if !truthy(a[0]) {
			return a[1], nil
		}
		return a[0], nil
	}},
}

func builtinNames() []string {
	names := make([]string, 0, len(builtinFuncs))
	for k := range builtinFuncs {
		names = append(names, k)
	}
	sortStrings(names)
	return names
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
