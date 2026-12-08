package expr

import (
	"strings"
	"testing"
)

func scope() ExprScope {
	return ExprScope{
		Input: map[string]any{"product": "teo", "count": 3},
		Outputs: map[string]any{
			"assess": map[string]any{
				"riskLevel":         "high",
				"breakingChanges":   []any{"a", "b"},
				"affectedResources": []any{},
			},
			"ci": map[string]any{"state": "ok"},
		},
		State: map[string]any{"n": 0, "branch": "release/teo"},
		Extra: map[string]any{"item": "x", "index": 2},
	}
}

func TestEvalComparisons(t *testing.T) {
	cases := []struct {
		src  string
		want any
	}{
		{`outputs.assess.riskLevel == "high"`, true},
		{`outputs.assess.riskLevel != "high"`, false},
		{`input.count > 2`, true},
		{`input.count >= 3`, true},
		{`input.count < 3`, false},
		{`input.product == "teo"`, true},
		// Different kinds are unequal, not an error.
		{`input.product == 1`, false},
		{`state.missing == null`, true},
		{`state.missing == "x"`, false},
	}
	for _, c := range cases {
		got, err := Eval(c.src, scope())
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEvalLogicAndShortCircuit(t *testing.T) {
	s := scope()
	cases := []struct {
		src  string
		want any
	}{
		{`input.count > 2 && input.product == "teo"`, true},
		{`input.count > 9 || input.product == "teo"`, true},
		{`!(input.count > 9)`, true},
		{`!outputs.ci.state`, false}, // non-empty string is truthy
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}

	// Short-circuit: the right side must not be evaluated when the left decides.
	// `nil.length` would error if evaluated.
	if v, err := Eval(`false && length(missing.value) > 0`, s); err != nil || v != false {
		t.Fatalf("&& must short-circuit: v=%v err=%v", v, err)
	}
	if v, err := Eval(`true || length(missing.value) > 0`, s); err != nil || v != true {
		t.Fatalf("|| must short-circuit: v=%v err=%v", v, err)
	}
}

func TestEvalArithmetic(t *testing.T) {
	s := scope()
	cases := []struct {
		src  string
		want any
	}{
		{`1 + 2`, 3},
		{`state.n + 1`, 1},
		{`input.count * 2`, 6},
		{`input.count / 2`, 1.5}, // true division: 3/2 is 1.5, not integer-truncated
		{`10 % 3`, 1},
		{`7 - 2`, 5},
		{`-5 + 10`, 5},
		// `+` concatenates when either side is not numeric.
		{`"release/" + input.product`, "release/teo"},
		{`input.product + "-1"`, "teo-1"},
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v (%T), want %v (%T)", c.src, got, got, c.want, c.want)
		}
	}
}

// TestEvalListConcat pins the list overload of `+`.
//
// Before this existed, `[a] + [b]` stringified to "[a][b]", which silently broke
// pipelines that append a fixed option to a list produced upstream (the
// "re-choose transport" entry in trip-flow). A silent stringify is worse than an
// error because the choice list renders, just wrongly.
func TestEvalListConcat(t *testing.T) {
	s := ExprScope{State: map[string]any{"xs": []any{"a", "b"}}}

	got, err := Eval(`state.xs + ["c"]`, s)
	if err != nil {
		t.Fatalf("list+list: %v", err)
	}
	list, ok := got.([]any)
	if !ok {
		t.Fatalf("list+list produced %T (%v), want []any", got, got)
	}
	want := []string{"a", "b", "c"}
	if len(list) != len(want) {
		t.Fatalf("got %v, want %v", list, want)
	}
	for i := range want {
		if list[i] != want[i] {
			t.Fatalf("got %v, want %v", list, want)
		}
	}

	// Appending to an empty list is the common "add one fixed option" case.
	empty, err := Eval(`default(state.nope, []) + ["only"]`, s)
	if err != nil {
		t.Fatalf("empty+list: %v", err)
	}
	if el, ok := empty.([]any); !ok || len(el) != 1 || el[0] != "only" {
		t.Fatalf("got %v, want [only]", empty)
	}
}

// TestEvalConcatOverloadOrder keeps the three meanings of `+` in the documented
// order: numbers add, lists merge, everything else concatenates as strings.
func TestEvalConcatOverloadOrder(t *testing.T) {
	s := ExprScope{}
	cases := []struct {
		src  string
		want any
	}{
		{`1 + 2`, 3},
		{`"x" + "y"`, "xy"},
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEvalDivisionByZeroIsError(t *testing.T) {
	// A silent Inf would propagate into a branch decision.
	if _, err := Eval(`1 / 0`, scope()); err == nil {
		t.Fatal("division by zero must be an error")
	}
	if _, err := Eval(`1 % 0`, scope()); err == nil {
		t.Fatal("modulo by zero must be an error")
	}
}

func TestEvalTernary(t *testing.T) {
	s := scope()
	cases := []struct {
		src  string
		want any
	}{
		{`input.count > 2 ? "many" : "few"`, "many"},
		{`input.count > 9 ? "many" : "few"`, "few"},
		// Nested ternaries associate to the right.
		{`false ? 1 : true ? 2 : 3`, 2},
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEvalBuiltins(t *testing.T) {
	s := scope()
	cases := []struct {
		src  string
		want any
	}{
		{`length(outputs.assess.breakingChanges)`, 2},
		{`length(outputs.assess.affectedResources)`, 0},
		{`upper(input.product)`, "TEO"},
		{`lower("TEO")`, "teo"},
		{`trim("  x  ")`, "x"},
		{`contains(state.branch, "teo")`, true},
		{`contains(outputs.assess.breakingChanges, "a")`, true},
		{`join(input.product, "-")`, "teo"},
		{`string(input.count)`, "3"},
		{`int("42")`, 42},
		{`bool("")`, false},
		{`default(missing.thing, "fallback")`, "fallback"},
		{`default(input.product, "fallback")`, "teo"},
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEvalIndexingDoesNotAbortOnWrongType(t *testing.T) {
	// A model may return a string where the pipeline expected a map. The
	// condition must read as false rather than aborting the release.
	s := ExprScope{Outputs: map[string]any{"assess": "ok"}}
	v, err := Eval(`outputs.assess.riskLevel == "high"`, s)
	if err != nil {
		t.Fatalf("indexing a non-map must not error: %v", err)
	}
	if v != false {
		t.Fatalf("got %v, want false", v)
	}
}

func TestEvalExtraScope(t *testing.T) {
	s := scope()
	cases := []struct {
		src  string
		want any
	}{
		{`item == "x"`, true},
		{`index == 2`, true},
		{`index > 1`, true},
	}
	for _, c := range cases {
		got, err := Eval(c.src, s)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEvalBoolTruthiness(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{`""`, false},
		{`"x"`, true},
		{`0`, false},
		{`1`, true},
		{`null`, false},
		{`false`, false},
		{`missing.deep.path`, false},
	}
	for _, c := range cases {
		got, err := EvalBool(c.src, scope())
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestValidateExprRejectsSyntaxErrors(t *testing.T) {
	bad := []string{
		`state.x == `,
		`(unclosed`,
		`"unterminated`,
		`1 +`,
		`a b`,
		`? :`,
		`f(`,
	}
	for _, src := range bad {
		if err := ValidateExpr(src); err == nil {
			t.Fatalf("%q should be rejected", src)
		}
	}
	good := []string{
		`state.x == "y"`,
		`length(a) > 0 && b.c == "d"`,
		`a ? b : c`,
		`-x + 1`,
	}
	for _, src := range good {
		if err := ValidateExpr(src); err != nil {
			t.Fatalf("%q should compile: %v", src, err)
		}
	}
}

func TestEvalUnknownFunctionListsAvailable(t *testing.T) {
	_, err := Eval(`nope(1)`, scope())
	if err == nil {
		t.Fatal("unknown function must error")
	}
	if !strings.Contains(err.Error(), "length") {
		t.Fatalf("error should list available functions, got: %v", err)
	}
}

func TestEvalOperatorPrecedence(t *testing.T) {
	cases := []struct {
		src  string
		want any
	}{
		{`1 + 2 * 3`, 7},
		{`(1 + 2) * 3`, 9},
		{`2 * 3 + 1`, 7},
		// comparison binds looser than arithmetic
		{`1 + 1 == 2`, true},
		// && binds tighter than ||
		{`false && false || true`, true},
		{`true || false && false`, true},
	}
	for _, c := range cases {
		got, err := Eval(c.src, scope())
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}
