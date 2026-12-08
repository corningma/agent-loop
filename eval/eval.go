// Package eval runs graded suites against a Loop, suitable for CI gating.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/runtime"
)

// Assertion is one graded check over a run result.
type Assertion struct {
	Name string
	// Check returns true to pass, or a string explaining the failure.
	Check func(res *runner.Result) any
}

// Passed evaluates the assertion.
func (a Assertion) Passed(res *runner.Result) (bool, string) {
	switch v := a.Check(res).(type) {
	case bool:
		if v {
			return true, ""
		}
		return false, "failed"
	case nil:
		return false, "failed"
	case string:
		return false, v
	default:
		return false, fmt.Sprint(v)
	}
}

// Case is one eval scenario.
type Case struct {
	Name     string
	Agent    string
	Message  string
	Inputs   map[string]any
	Expect   []Assertion
	MaxTurns int
}

// CaseResult is the graded outcome.
type CaseResult struct {
	Name       string   `json:"name"`
	Passed     bool     `json:"passed"`
	Failures   []string `json:"failures"`
	DurationMs int64    `json:"durationMs"`
	CostUSD    float64  `json:"costUsd"`
	Turns      int      `json:"turns"`
	Output     string   `json:"output"`
}

// Report is the whole suite outcome.
type Report struct {
	Suite      string       `json:"suite"`
	Total      int          `json:"total"`
	Passed     int          `json:"passed"`
	Failed     int          `json:"failed"`
	Score      float64      `json:"score"`
	Cases      []CaseResult `json:"cases"`
	DurationMs int64        `json:"durationMs"`
	CostUSD    float64      `json:"costUsd"`
}

// Options tunes the runner.
type Options struct {
	Concurrency int
}

// Run executes a suite.
func Run(ctx context.Context, loop *runtime.Loop, suite string, cases []Case, opts Options) (*Report, error) {
	started := time.Now()
	results := make([]CaseResult, len(cases))

	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(cases) {
		concurrency = len(cases)
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		next int
	)
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= len(cases) {
					return
				}
				results[i] = runCase(ctx, loop, cases[i])
			}
		}()
	}
	wg.Wait()

	report := &Report{Suite: suite, Total: len(results), Cases: results, DurationMs: time.Since(started).Milliseconds()}
	for _, r := range results {
		report.CostUSD += r.CostUSD
		if r.Passed {
			report.Passed++
		}
	}
	report.Failed = report.Total - report.Passed
	if report.Total > 0 {
		report.Score = float64(report.Passed) / float64(report.Total)
	}
	return report, nil
}

func runCase(ctx context.Context, loop *runtime.Loop, c Case) CaseResult {
	started := time.Now()
	result, err := loop.Run(ctx, c.Agent, runner.Input{
		Message:  c.Message,
		Inputs:   c.Inputs,
		MaxTurns: c.MaxTurns,
	}, runtime.RunOptions{})

	if err != nil {
		return CaseResult{
			Name:       c.Name,
			Failures:   []string{"run failed to start: " + err.Error()},
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	failures := []string{}
	for _, a := range c.Expect {
		if ok, reason := a.Passed(result); !ok {
			failures = append(failures, a.Name+": "+reason)
		}
	}
	if result.Status != runner.StatusCompleted {
		msg := ""
		if result.Error != nil {
			msg = result.Error.Code + ": " + result.Error.Message
		}
		failures = append(failures, "run status "+result.Status+": "+msg)
	}

	output := result.Output
	if len(output) > 2000 {
		output = output[:2000]
	}
	return CaseResult{
		Name:       c.Name,
		Passed:     len(failures) == 0,
		Failures:   failures,
		DurationMs: time.Since(started).Milliseconds(),
		CostUSD:    result.CostUSD,
		Turns:      result.Turns,
		Output:     output,
	}
}

// --- common assertions -----------------------------------------------------

// OutputContains passes when the answer contains s.
func OutputContains(s string) Assertion {
	return Assertion{
		Name: fmt.Sprintf("output contains %q", s),
		Check: func(r *runner.Result) any {
			if strings.Contains(r.Output, s) {
				return true
			}
			return "output did not contain " + s
		},
	}
}

// OutputMatches passes when the answer matches re.
func OutputMatches(re *regexp.Regexp) Assertion {
	return Assertion{
		Name: "output matches " + re.String(),
		Check: func(r *runner.Result) any {
			if re.MatchString(r.Output) {
				return true
			}
			return "output did not match " + re.String()
		},
	}
}

// ToolCalled passes when the named tool ran at least once.
func ToolCalled(name string) Assertion {
	return Assertion{
		Name: "tool " + name + " called",
		Check: func(r *runner.Result) any {
			for _, tc := range r.ToolCalls {
				if tc.Name == name && !tc.Denied {
					return true
				}
			}
			return "tool " + name + " was not called"
		},
	}
}

// ToolNotCalled passes when the named tool never ran.
func ToolNotCalled(name string) Assertion {
	return Assertion{
		Name: "tool " + name + " not called",
		Check: func(r *runner.Result) any {
			for _, tc := range r.ToolCalls {
				if tc.Name == name {
					return "tool " + name + " was called"
				}
			}
			return true
		},
	}
}

// StructuredHas passes when a dotted path in the structured payload exists
// (and equals expected when expected is non-nil; compare is by string form).
func StructuredHas(path string, expected any) Assertion {
	label := "structured." + path
	if expected != nil {
		label += fmt.Sprintf(" = %v", expected)
	}
	return Assertion{
		Name: label,
		Check: func(r *runner.Result) any {
			value, ok := Dig(r.Structured, path)
			if !ok {
				return "structured." + path + " missing"
			}
			if expected == nil {
				return true
			}
			if fmt.Sprint(value) == fmt.Sprint(expected) {
				return true
			}
			return fmt.Sprintf("structured.%s = %v", path, value)
		},
	}
}

// UnderCost passes when the run cost is below usd.
func UnderCost(usd float64) Assertion {
	return Assertion{
		Name: fmt.Sprintf("cost < $%.4f", usd),
		Check: func(r *runner.Result) any {
			if r.CostUSD < usd {
				return true
			}
			return fmt.Sprintf("cost $%.6f", r.CostUSD)
		},
	}
}

// UnderTurns passes when the run used at most n turns.
func UnderTurns(n int) Assertion {
	return Assertion{
		Name: fmt.Sprintf("turns <= %d", n),
		Check: func(r *runner.Result) any {
			if r.Turns <= n {
				return true
			}
			return fmt.Sprintf("used %d turns", r.Turns)
		},
	}
}

// Dig walks a dotted path through nested maps and slices.
//
// It understands map[string]any (the JSON shape) and slices of it. Typed Go
// structs reached through the path are also supported via reflection-free type
// switches for the concrete types the framework produces.
func Dig(value any, path string) (any, bool) {
	if path == "" {
		return value, value != nil
	}
	current := value
	for _, key := range splitPath(path) {
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[key]
			if !ok {
				return nil, false
			}
			current = next
		case []any:
			var idx int
			if _, err := fmt.Sscanf(key, "%d", &idx); err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			current = node[idx]
		default:
			// Fall back to a JSON round trip so typed payloads (e.g. the finish
			// tool's struct) are addressable with the same paths.
			jsonValue, ok := toJSONMap(current)
			if !ok {
				return nil, false
			}
			next, found := jsonValue[key]
			if !found {
				return nil, false
			}
			current = next
		}
	}
	return current, true
}

func toJSONMap(v any) (map[string]any, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, false
	}
	return out, true
}

func splitPath(path string) []string {
	parts := strings.Split(path, ".")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
