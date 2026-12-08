package runtime_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/internaltest"
	"github.com/corningma/agent-loop/runtime"
)

// ---------------------------------------------------------------------------
// choose 节点：多选一，返回选中值（不是 yes/no）
//
// 这些用例钉住的是"选错会订错票"这类后果，所以校验、兜底、回边各一条。
// ---------------------------------------------------------------------------

// choicePipeline is a minimal two-choice pipeline used by the cases below.
const choicePipeline = `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: chooser
    entry: seed
    nodes:
      - id: seed
        kind: compute
        set:
          options: '["train", "plane"]'
        next: pick
      - id: pick
        kind: choose
        question: "how to get to ${input.dest}?"
        options: 'state.options'
        save: transport
        next: done
      - id: done
        kind: compute
        set:
          picked: 'state.transport'
`

func buildChoiceLoop(t *testing.T, yaml string) (*runtime.Loop, *internaltest.Harness) {
	t.Helper()
	cfg := pipelineConfig(t, yaml)
	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	t.Cleanup(func() { _ = loop.Close() })
	return loop, h
}

// TestChooseStoresPickedValue: the picked value must land in state and be
// readable downstream as ${state.x}.
func TestChooseStoresPickedValue(t *testing.T) {
	loop, _ := buildChoiceLoop(t, choicePipeline)

	var asked string
	var offered []flow.Choice
	res, err := loop.RunFlow(context.Background(), "chooser",
		map[string]any{"dest": "A地"}, runtime.FlowOptions{
			Chooser: func(_ context.Context, q string, opts []flow.Choice) (string, error) {
				asked = q
				offered = opts
				return "plane", nil
			},
		})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}

	// The question is a template and must render the input.
	if !strings.Contains(asked, "A地") {
		t.Fatalf("question did not render: %q", asked)
	}
	if len(offered) != 2 || offered[1].Value != "plane" {
		t.Fatalf("options not presented correctly: %+v", offered)
	}
	final, _ := res.Result.(map[string]any)
	if final["picked"] != "plane" {
		t.Fatalf("picked = %v, want plane", final["picked"])
	}
}

// TestChooseRejectsUnpresentedValue is the safety property that matters most:
// a stale UI or a typo must not book something the human never saw.
func TestChooseRejectsUnpresentedValue(t *testing.T) {
	loop, _ := buildChoiceLoop(t, choicePipeline)

	res, err := loop.RunFlow(context.Background(), "chooser", map[string]any{}, runtime.FlowOptions{
		Chooser: func(context.Context, string, []flow.Choice) (string, error) {
			return "helicopter", nil // never offered
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status == "completed" {
		t.Fatal("an option that was never presented must be rejected")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "not one of") {
		t.Fatalf("expected a rejection naming the problem, got %+v", res.Error)
	}
}

// TestChooseWithoutChooserFailsOrFallsBack: no interactive channel must not
// silently pick the first option (that books a train nobody agreed to).
func TestChooseWithoutChooserFailsOrFallsBack(t *testing.T) {
	loop, _ := buildChoiceLoop(t, choicePipeline)

	res, err := loop.RunFlow(context.Background(), "chooser", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status == "completed" {
		t.Fatal("no chooser and no default must fail rather than guess")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "needs a chooser") {
		t.Fatalf("expected a clear 'needs a chooser' error, got %+v", res.Error)
	}
}

// TestChooseDefaultIsUsedWhenNoChooser: an explicit fallback is honoured, and
// it is visible in the node output as source=default so an audit can tell the
// difference between a human decision and an automated one.
func TestChooseDefaultIsUsedWhenNoChooser(t *testing.T) {
	loop, _ := buildChoiceLoop(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: withdefault
    entry: pick
    nodes:
      - id: pick
        kind: choose
        question: "pick?"
        options: '["a", "b"]'
        save: chosen
        default: "a"
        next: done
      - id: done
        kind: compute
        set: { picked: 'state.chosen' }
`)
	res, err := loop.RunFlow(context.Background(), "withdefault", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	final, _ := res.Result.(map[string]any)
	if final["picked"] != "a" {
		t.Fatalf("default not applied: %v", final)
	}
	out, _ := res.Outputs["pick"].(map[string]any)
	if out["source"] != "default" {
		t.Fatalf("source marker missing: %v", out)
	}
}

// TestChooseAcceptsStructuredOptions: a query node returns objects with
// value/label, so the label can be human-friendly while the value stays a
// stable machine id.
func TestChooseAcceptsStructuredOptions(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: structured
    entry: seed
    nodes:
      - id: seed
        kind: compute
        set:
          opts: '[{"value":"G1","label":"G1 高铁 ¥553"},{"value":"CA1","label":"CA1 航班 ¥1280"}]'
        next: pick
      - id: pick
        kind: choose
        question: "pick?"
        options: 'state.opts'
        save: t
        next: done
      - id: done
        kind: compute
        set: { picked: 'state.t' }
`)
	// Config already carries the pipeline, so do NOT also pass Flows: that would
	// register the same flow twice and fail with "duplicate flow".
	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	var labels []string
	res, err := loop.RunFlow(context.Background(), "structured", map[string]any{}, runtime.FlowOptions{
		Chooser: func(_ context.Context, _ string, opts []flow.Choice) (string, error) {
			for _, o := range opts {
				labels = append(labels, o.Label)
			}
			return "CA1", nil
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	if len(labels) != 2 || !strings.Contains(labels[0], "高铁") {
		t.Fatalf("labels not preserved: %v", labels)
	}
	final, _ := res.Result.(map[string]any)
	if final["picked"] != "CA1" {
		t.Fatalf("picked = %v, want CA1", final["picked"])
	}
}

// TestChooseChooserErrorFailsTheNode: a transport failure (SMS gateway down)
// must surface, not be swallowed as "picked nothing".
func TestChooseChooserErrorFailsTheNode(t *testing.T) {
	loop, _ := buildChoiceLoop(t, choicePipeline)

	res, err := loop.RunFlow(context.Background(), "chooser", map[string]any{}, runtime.FlowOptions{
		Chooser: func(context.Context, string, []flow.Choice) (string, error) {
			return "", errors.New("sms gateway unavailable")
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status == "completed" {
		t.Fatal("a chooser error must fail the node")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "sms gateway") {
		t.Fatalf("the reason must survive: %+v", res.Error)
	}
}

// ---------------------------------------------------------------------------
// 回边（方案 A）：换交通只回到选择点，不重跑前置步骤
// ---------------------------------------------------------------------------

// TestRebookEdgeReturnsToChoiceOnly is the core of 方案 A: the trace must show
// pick_transport visited twice while query_routes and notify_initial are
// visited once. Re-querying and re-texting on every change is exactly the
// behaviour the user asked to avoid.
func TestRebookEdgeReturnsToChoiceOnly(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: trip
    entry: parse
    maxSteps: 60
    nodes:
      - id: parse
        kind: compute
        set:
          rebook: '"false"'
          transportCount: '0'
        next: query

      - id: query
        kind: go
        action: test-trip-query
        next: notify

      - id: notify
        kind: go
        action: test-trip-notify
        next: pick

      - id: pick
        kind: choose
        question: "pick transport"
        options: '["train", "plane"]'
        save: transport
        next: book

      - id: book
        kind: go
        action: test-trip-book
        next: check

      - id: check
        kind: branch
        routes:
          - when: 'outputs.book.needsRebook == true && state.transportCount < 3'
            to: prepare_rebook
        else: done

      - id: prepare_rebook
        kind: compute
        set:
          transportCount: 'state.transportCount + 1'
        next: pick

      - id: done
        kind: compute
        set: { finished: 'true' }
`)

	var queryCalls, notifyCalls, bookCalls int
	flow.RegisterAction("test-trip-query", func(ctx *flow.Context) (any, error) {
		queryCalls++
		return map[string]any{"ok": true}, nil
	})
	flow.RegisterAction("test-trip-notify", func(ctx *flow.Context) (any, error) {
		notifyCalls++
		return map[string]any{"sent": true}, nil
	})
	flow.RegisterAction("test-trip-book", func(ctx *flow.Context) (any, error) {
		bookCalls++
		// Change our mind once, then succeed.
		return map[string]any{"needsRebook": bookCalls == 1}, nil
	})
	t.Cleanup(func() {
		flow.UnregisterAction("test-trip-query")
		flow.UnregisterAction("test-trip-notify")
		flow.UnregisterAction("test-trip-book")
	})

	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	var picks []string
	res, err := loop.RunFlow(context.Background(), "trip", map[string]any{}, runtime.FlowOptions{
		Chooser: func(_ context.Context, _ string, opts []flow.Choice) (string, error) {
			v := opts[len(picks)%len(opts)].Value
			picks = append(picks, v)
			return v, nil
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}

	if queryCalls != 1 {
		t.Errorf("query ran %d times, want 1 (rebook must NOT re-query routes)", queryCalls)
	}
	if notifyCalls != 1 {
		t.Errorf("notify ran %d times, want 1 (rebook must NOT re-send the SMS)", notifyCalls)
	}
	if bookCalls != 2 {
		t.Errorf("book ran %d times, want 2 (initial + one rebook)", bookCalls)
	}
	if len(picks) != 2 {
		t.Errorf("human was asked %d times, want 2", len(picks))
	}

	visits := map[string]int{}
	for _, tr := range res.Trace {
		visits[tr.NodeID] = tr.Visits
	}
	if visits["pick"] != 2 {
		t.Errorf("pick visited %d times, want 2", visits["pick"])
	}
	if visits["query"] != 1 || visits["notify"] != 1 {
		t.Errorf("early stages re-ran: query=%d notify=%d", visits["query"], visits["notify"])
	}
}

// TestRebookIsBounded: a traveller who keeps changing their mind must not loop
// forever; the count guard routes to a terminal node.
func TestRebookIsBounded(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: bounded
    entry: parse
    maxSteps: 80
    nodes:
      - id: parse
        kind: compute
        set:
          transportCount: '0'
        next: pick
      - id: pick
        kind: choose
        question: "pick"
        options: '["a", "b"]'
        save: transport
        next: book
      - id: book
        kind: go
        action: test-bounded-book
        next: check
      - id: check
        kind: branch
        routes:
          - when: 'outputs.book.needsRebook == true && state.transportCount < 2'
            to: bump
          - when: 'outputs.book.needsRebook == true'
            to: escalate
        else: done
      - id: bump
        kind: compute
        set:
          transportCount: 'state.transportCount + 1'
        next: pick
      - id: escalate
        kind: compute
        set: { status: '"needs_human"' }
      - id: done
        kind: compute
        set: { finished: 'true' }
`)
	bookCalls := 0
	flow.RegisterAction("test-bounded-book", func(ctx *flow.Context) (any, error) {
		bookCalls++
		return map[string]any{"needsRebook": true}, nil // never satisfied
	})
	t.Cleanup(func() { flow.UnregisterAction("test-bounded-book") })

	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	res, err := loop.RunFlow(context.Background(), "bounded", map[string]any{}, runtime.FlowOptions{
		Chooser: func(_ context.Context, _ string, opts []flow.Choice) (string, error) {
			return opts[0].Value, nil
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	final, _ := res.Result.(map[string]any)
	if final["status"] != "needs_human" {
		t.Fatalf("expected escalation after the retry cap, got %v", final)
	}
	// Initial + 2 rebooks = 3, then the guard routes out.
	if bookCalls != 3 {
		t.Fatalf("book ran %d times, want 3 (bounded)", bookCalls)
	}
}

// TestChooseRequiresSaveAndOptions is a load-time contract: a choose node with
// no save key would pick a value nobody can read.
func TestChooseRequiresSaveAndOptions(t *testing.T) {
	path := writeTempYAML(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
defaults:
  model: m
pipelines:
  - name: bad
    entry: pick
    nodes:
      - id: pick
        kind: choose
        question: "pick?"
`)
	_, err := config.Load(config.LoadOptions{Path: path})
	if err == nil {
		t.Fatal("expected a validation error")
	}
	for _, want := range []string{"options", "save"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should mention %q: %v", want, err)
		}
	}
}

// TestChooseNoticeIsSeparateFromQuestion pins the split that fixed "the repeat
// prompt looked identical to the first one".
//
// The notice must reach the client as its own field (so a UI can style it as a
// banner) and must NOT be appended to the question text. Regression here is
// silent: the panel still renders, it just becomes indistinguishable from the
// first prompt and operators read it as "the flow hung".
func TestChooseNoticeIsSeparateFromQuestion(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: noticed
    entry: seed
    nodes:
      - id: seed
        kind: compute
        set:
          hint: '"（已退票，请重新选择）"'
        next: pick
      - id: pick
        kind: choose
        question: "去 ${input.dest}，选哪种交通？"
        notice: '${state.hint}'
        options: '["train", "plane"]'
        save: transport
        next: done
      - id: done
        kind: compute
        set: { picked: 'state.transport' }
`)
	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	// Capture the choice.requested event the viewer consumes.
	var (
		gotQuestion string
		gotNotice   string
	)
	res, err := loop.RunFlow(context.Background(), "noticed",
		map[string]any{"dest": "北京"}, runtime.FlowOptions{
			Chooser: func(_ context.Context, q string, opts []flow.Choice) (string, error) {
				gotQuestion = q
				return "train", nil
			},
			OnEvent: func(ev core.Event) {
				if ev.Type != core.EventChoiceReq {
					return
				}
				if q, ok := ev.Data["question"].(string); ok {
					gotQuestion = q
				}
				if n, ok := ev.Data["notice"].(string); ok {
					gotNotice = n
				}
			},
		})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}

	// The notice is its own field, and it rendered from state.
	if gotNotice != "（已退票，请重新选择）" {
		t.Fatalf("notice = %q, want the rendered hint", gotNotice)
	}
	// The question must stay clean: no hint text glued onto the end.
	if strings.Contains(gotQuestion, "已退票") {
		t.Fatalf("question must not absorb the notice: %q", gotQuestion)
	}
	if !strings.Contains(gotQuestion, "北京") {
		t.Fatalf("question did not render the input: %q", gotQuestion)
	}
}
