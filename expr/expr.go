// Package expr: expression engine for declarative pipelines.
//
// This file implements a small CEL-flavoured expression language so that a
// pipeline node's decision logic (branch conditions, loop conditions, computed
// values) can live in YAML instead of Go closures.
//
// Deliberately NOT a general-purpose language. It is read-only over a scope
// (input / outputs / state / extra) plus a fixed set of pure functions. There is
// no assignment, no statement, no loop construct: sequencing belongs to the flow
// graph, and "state writing" is expressed explicitly by a compute node's `set:`
// block so side effects stay visible in the YAML.
//
// Grammar (precedence low → high):
//
//	ternary   := or ( '?' ternary ':' ternary )?
//	or        := and ( '||' and )*
//	and       := cmp ( '&&' cmp )*
//	cmp       := unary ( ('=='|'!='|'<'|'>'|'<='|'>=') unary )?
//	unary     := ('!'|'-')? postfix
//	postfix   := primary ( '.' ident | '[' expr ']' | '(' args ')' )*
//	primary   := string | number | 'true' | 'false' | 'null' | ident | '(' expr ')'
package expr

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ExprScope is what an expression may read.
type ExprScope struct {
	Input   map[string]any
	Outputs map[string]any
	State   map[string]any
	Extra   map[string]any
}

// Eval compiles and evaluates src in one step.
//
// Compilation is not cached: expressions appear once per node per run, and a
// parse is microseconds. Caching would add shared state for no measurable gain.
func Eval(src string, scope ExprScope) (any, error) {
	node, err := parseExpr(src)
	if err != nil {
		return nil, core_exprErr(src, err)
	}
	v, err := node.eval(scope)
	if err != nil {
		return nil, core_exprErr(src, err)
	}
	return v, nil
}

// EvalBool evaluates src and converts the result to a decision.
//
// Truthiness is permissive on purpose: `when: outputs.assess` should work for a
// non-empty assessment, and `when: length(x) > 0` must obviously work too. A
// strict-bool rule would force users to write `!= null && != ""` everywhere.
func EvalBool(src string, scope ExprScope) (bool, error) {
	v, err := Eval(src, scope)
	if err != nil {
		return false, err
	}
	return truthy(v), nil
}

// ValidateExpr checks syntax without a scope, for load-time validation.
func ValidateExpr(src string) error {
	_, err := parseExpr(src)
	return err
}

func core_exprErr(src string, err error) error {
	return fmt.Errorf("expression %q: %w", src, err)
}

// truthy implements the permissive truth conversion used by conditions.
//
//	null / missing / false / 0 / "" / empty slice / empty map → false
//	everything else → true
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// ---------------------------------------------------------------------------
// values
// ---------------------------------------------------------------------------

// exprNode is a parsed expression.
type exprNode interface {
	eval(scope ExprScope) (any, error)
}

type literalNode struct{ v any }

func (n literalNode) eval(ExprScope) (any, error) { return n.v, nil }

// identNode is a bare identifier; it resolves against the scope roots plus any
// extra key ("item", "index", "prev" inside map/loop bodies).
type identNode struct{ name string }

func (n identNode) eval(scope ExprScope) (any, error) {
	switch n.name {
	case "input":
		return scope.Input, nil
	case "outputs":
		return scope.Outputs, nil
	case "state":
		return scope.State, nil
	}
	if scope.Extra != nil {
		if v, ok := scope.Extra[n.name]; ok {
			return v, nil
		}
	}
	// Unknown bare identifiers resolve to nil rather than erroring: a condition
	// like `when: optional_flag` should read as false, not crash the run. Typos
	// are caught by the load-time validator, which knows the graph.
	return nil, nil
}

type memberNode struct {
	recv exprNode
	key  exprNode
}

func (n memberNode) eval(scope ExprScope) (any, error) {
	recv, err := n.recv.eval(scope)
	if err != nil {
		return nil, err
	}
	key, err := n.key.eval(scope)
	if err != nil {
		return nil, err
	}
	return index(recv, key)
}

// index reads map[key] or slice[key]; a missing key yields nil.
//
// Indexing a non-indexable value (a string where a map was expected) also
// yields nil instead of an error. Rationale: this engine drives control flow,
// and a condition over a value the model did not produce in the expected shape
// should read as "false" and route to the else branch — not abort a release
// mid-flight. Type errors are still caught at load time for literal mistakes,
// and a compute node that truly needs a map can assert with length()/keys().
func index(recv, key any) (any, error) {
	switch r := recv.(type) {
	case map[string]any:
		k, ok := key.(string)
		if !ok {
			return nil, nil
		}
		return r[k], nil
	case []any:
		n, ok := toInt(key)
		if !ok {
			return nil, nil
		}
		if n < 0 || n >= len(r) {
			return nil, nil
		}
		return r[n], nil
	case nil:
		return nil, nil
	}
	return nil, nil
}

type unaryNode struct {
	op  string
	sub exprNode
}

func (n unaryNode) eval(scope ExprScope) (any, error) {
	v, err := n.sub.eval(scope)
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "!":
		return !truthy(v), nil
	case "-":
		f, ok := toFloat(v)
		if !ok {
			return nil, fmt.Errorf("cannot negate %s", typeName(v))
		}
		return -f, nil
	}
	return nil, fmt.Errorf("unknown unary operator %q", n.op)
}

type binaryNode struct {
	op          string
	left, right exprNode
}

func (n binaryNode) eval(scope ExprScope) (any, error) {
	// Short-circuit: the right side must not be evaluated when the left decides.
	if n.op == "&&" || n.op == "||" {
		l, err := n.left.eval(scope)
		if err != nil {
			return nil, err
		}
		lt := truthy(l)
		if n.op == "&&" && !lt {
			return false, nil
		}
		if n.op == "||" && lt {
			return true, nil
		}
		r, err := n.right.eval(scope)
		if err != nil {
			return nil, err
		}
		return truthy(r), nil
	}

	l, err := n.left.eval(scope)
	if err != nil {
		return nil, err
	}
	r, err := n.right.eval(scope)
	if err != nil {
		return nil, err
	}

	switch n.op {
	case "==":
		return equalValues(l, r), nil
	case "!=":
		return !equalValues(l, r), nil
	case "<", ">", "<=", ">=":
		return compare(n.op, l, r)
	case "+":
		// Overloaded in the order users expect:
		//   1. two numbers  -> arithmetic
		//   2. two lists    -> concatenation
		//   3. otherwise    -> string concatenation
		// List support matters for pipelines: a choose node often needs to append
		// a fixed option ("← 重新选择") to a list produced upstream, and without
		// this the array silently stringifies into "[a, b][c]".
		if lf, ok := toFloat(l); ok {
			if rf, ok := toFloat(r); ok {
				return normalizeNumber(lf + rf), nil
			}
		}
		if ll, ok := l.([]any); ok {
			if rl, ok := r.([]any); ok {
				out := make([]any, 0, len(ll)+len(rl))
				out = append(out, ll...)
				out = append(out, rl...)
				return out, nil
			}
		}
		return toString(l) + toString(r), nil
	case "-", "*", "/", "%":
		return arith(n.op, l, r)
	}
	return nil, fmt.Errorf("unknown operator %q", n.op)
}

// arith performs numeric arithmetic. Division and modulo by zero are errors
// rather than Inf/NaN: a silent Inf propagates into branch decisions.
func arith(op string, l, r any) (any, error) {
	lf, lok := toFloat(l)
	rf, rok := toFloat(r)
	if !lok || !rok {
		return nil, fmt.Errorf("operator %q needs numbers, got %s and %s",
			op, typeName(l), typeName(r))
	}
	switch op {
	case "-":
		return normalizeNumber(lf - rf), nil
	case "*":
		return normalizeNumber(lf * rf), nil
	case "/":
		if rf == 0 {
			return nil, fmt.Errorf("division by zero")
		}
		return normalizeNumber(lf / rf), nil
	case "%":
		if rf == 0 {
			return nil, fmt.Errorf("modulo by zero")
		}
		return normalizeNumber(math.Mod(lf, rf)), nil
	}
	return nil, fmt.Errorf("unknown arithmetic operator %q", op)
}

// normalizeNumber keeps whole results as int so `state.n + 1` stays comparable
// with integer literals and prints without a trailing .0.
func normalizeNumber(f float64) any {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return int(f)
	}
	return f
}

type ternaryNode struct {
	cond, then, other exprNode
}

func (n ternaryNode) eval(scope ExprScope) (any, error) {
	c, err := n.cond.eval(scope)
	if err != nil {
		return nil, err
	}
	if truthy(c) {
		return n.then.eval(scope)
	}
	return n.other.eval(scope)
}

type callNode struct {
	name string
	args []exprNode
}

func (n callNode) eval(scope ExprScope) (any, error) {
	fn, ok := builtinFuncs[n.name]
	if !ok {
		return nil, fmt.Errorf("unknown function %q (available: %s)",
			n.name, strings.Join(builtinNames(), ", "))
	}
	if len(n.args) != fn.arity && fn.arity >= 0 {
		return nil, fmt.Errorf("%s expects %d argument(s), got %d", n.name, fn.arity, len(n.args))
	}
	args := make([]any, len(n.args))
	for i, a := range n.args {
		v, err := a.eval(scope)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return fn.fn(args)
}

// ---------------------------------------------------------------------------
// comparison helpers
// ---------------------------------------------------------------------------

// equalValues compares loosely across numeric types but strictly across kinds.
// Different kinds are simply unequal — comparing a string to a number should
// make a condition false, not abort the pipeline with a type error.
func equalValues(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if af, ok := toFloat(a); ok {
		if bf, ok := toFloat(b); ok {
			return af == bf
		}
		return false
	}
	switch at := a.(type) {
	case string:
		bs, ok := b.(string)
		return ok && at == bs
	case bool:
		bb, ok := b.(bool)
		return ok && at == bb
	case []any:
		bt, ok := b.([]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for i := range at {
			if !equalValues(at[i], bt[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for k, av := range at {
			bv, exists := bt[k]
			if !exists || !equalValues(av, bv) {
				return false
			}
		}
		return true
	}
	return false
}

func compare(op string, a, b any) (any, error) {
	// Numeric comparison when both sides are numeric.
	if af, ok := toFloat(a); ok {
		if bf, ok := toFloat(b); ok {
			return applyOrder(op, af, bf), nil
		}
	}
	// Lexicographic comparison when both sides are strings.
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok {
			return applyOrder(op, cmpStrings(as, bs), 0), nil
		}
	}
	// Incomparable operand types yield false rather than an error.
	//
	// This matters because expressions guard control flow: `state.count < 3`
	// where count was never set (null) is a normal first-run state, not a
	// programming mistake. Failing the whole pipeline there would make every
	// optional counter crash on its first iteration. Genuine typos are caught by
	// ValidateExpr at load time, and a compute node that needs a strict check can
	// use default(x, 0) to make the intent explicit.
	return false, nil
}

func cmpStrings(a, b string) float64 {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func applyOrder(op string, a, b float64) bool {
	switch op {
	case "<":
		return a < b
	case ">":
		return a > b
	case "<=":
		return a <= b
	case ">=":
		return a >= b
	}
	return false
}

// ---------------------------------------------------------------------------
// coercion helpers
// ---------------------------------------------------------------------------

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// toInt accepts numeric values and numeric strings (facilitating gh/git output).
func toInt(v any) (int, bool) {
	if f, ok := toFloat(v); ok {
		if math.Trunc(f) != f {
			return 0, false
		}
		return int(f), true
	}
	if s, ok := v.(string); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return n, true
		}
	}
	return 0, false
}

func toString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		// Avoid "3.000000" for whole numbers: these strings end up in branch
		// names and PR titles.
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = toString(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		ks := make([]string, 0, len(t))
		for k := range t {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		parts := make([]string, len(ks))
		for i, k := range ks {
			parts[i] = k + "=" + toString(t[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case string:
		return "string"
	case int, int32, int64, uint, uint64:
		return "int"
	case float32, float64:
		return "float"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	}
	return fmt.Sprintf("%T", v)
}
