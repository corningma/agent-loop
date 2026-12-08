package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/enterprise/agentloop/core"
)

// Executor runs flows.
type Executor struct {
	registry *Registry
	// DefaultTimeout bounds one node attempt.
	DefaultTimeout time.Duration
	// OnNodeComplete is called after every node (checkpointing hook).
	//
	// next is the node the executor is about to run ("" when the flow ends).
	// It is passed already-resolved so a checkpoint can record it and a resume
	// does not have to re-execute the current node to rediscover the successor.
	OnNodeComplete func(ctx *Context, nodeID, next string, output any, visits map[string]int, outputs map[string]any)
}

// NewExecutor builds an executor.
func NewExecutor(registry *Registry) *Executor {
	return &Executor{registry: registry, DefaultTimeout: 120 * time.Second}
}

// RunInput is the start state of a flow run.
type RunInput struct {
	RunID string
	Input map[string]any
	// Resume restarts from a specific node with prior outputs (checkpointing).
	Resume *ResumeState
}

// ResumeState restores a partially executed flow.
type ResumeState struct {
	NodeID  string
	Visits  map[string]int
	Outputs map[string]any
}

// Run executes a flow to completion.
//
// Contract:
//   - a node returns its output, stored in Outputs[nodeID] (last write wins);
//   - control transfers via Next/NextFunc/the node's own returned target;
//   - a node with no successor ends the flow;
//   - failures retry per node, then route via OnErrorNext or fail the flow.
func (e *Executor) Run(ctx *Context, flowName string, in RunInput) (*RunResult, error) {
	def, err := e.registry.Get(flowName)
	if err != nil {
		return nil, err
	}

	started := time.Now()
	if ctx.Ctx == nil {
		ctx.Ctx = context.Background()
	}
	ctx.RunID = in.RunID
	ctx.Input = in.Input
	if ctx.Outputs == nil {
		ctx.Outputs = map[string]any{}
	}
	if ctx.State == nil {
		ctx.State = map[string]any{}
	}
	if in.Resume != nil {
		for k, v := range in.Resume.Outputs {
			ctx.Outputs[k] = v
		}
	}

	visits := map[string]int{}
	currentID := def.Entry
	if in.Resume != nil && in.Resume.NodeID != "" {
		currentID = in.Resume.NodeID
		for id, n := range in.Resume.Visits {
			visits[id] = n
		}
	}
	// The first node receives the flow input as its "previous" value so a leading
	// transform can validate or normalise it without a passthrough node.
	prev := any(in.Input)
	ctx.State["__prev"] = prev

	maxSteps := def.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 200
	}

	trace := make([]TraceEntry, 0, len(def.Nodes))
	status := "completed"
	var failure *RunError
	steps := 0

	// No "pre-announce" node.start here: the loop below emits one event per
	// node with kind/visit. An extra event for the entry node made every
	// consumer (viewer counters, traces) count it twice.

	for {
		steps++
		if steps > maxSteps {
			failure = &RunError{
				Code:    string(core.CodeFlowNodeFailed),
				Message: fmt.Sprintf("flow %q exceeded %d node transitions (possible infinite cycle)", def.Name, maxSteps),
			}
			status = "failed"
			break
		}
		if err := ctx.Ctx.Err(); err != nil {
			failure = &RunError{Code: string(core.CodeAborted), Message: "flow aborted by caller"}
			status = "cancelled"
			break
		}

		node := findNode(def, currentID)
		if node == nil {
			failure = &RunError{
				Code:    string(core.CodeFlowInvalid),
				Message: fmt.Sprintf("flow %q references unknown node %q", def.Name, currentID),
			}
			status = "failed"
			break
		}
		visits[node.ID]++

		if node.When != nil && !node.When(ctx) {
			trace = append(trace, TraceEntry{NodeID: node.ID, Kind: node.Kind, Status: TraceSkipped, Visits: visits[node.ID]})
			ctx.Emit(core.EventNodeFinish, map[string]any{"flow": def.Name, "node": node.ID, "status": TraceSkipped})
			next, _ := e.successor(node, nil, ctx)
			if next == "" {
				break
			}
			currentID = next
			continue
		}

		nodeStarted := time.Now()
		ctx.Emit(core.EventNodeStart, map[string]any{
			"flow": def.Name, "node": node.ID, "kind": node.Kind, "visit": visits[node.ID],
		})

		output, nextOverride, nodeErr := e.runNode(ctx, def, node, prev)
		duration := time.Since(nodeStarted)

		if nodeErr != nil {
			classified := core.From(nodeErr, core.CodeFlowNodeFailed, "node %q failed", node.ID)
			if core.IsAborted(classified) {
				trace = append(trace, TraceEntry{NodeID: node.ID, Kind: node.Kind, Status: TraceError, DurationMs: duration.Milliseconds(), Visits: visits[node.ID]})
				failure = &RunError{Code: string(core.CodeAborted), Message: classified.Message}
				status = "cancelled"
				break
			}
			if node.OnErrorNext != "" {
				trace = append(trace, TraceEntry{NodeID: node.ID, Kind: node.Kind, Status: TraceError, DurationMs: duration.Milliseconds(), Visits: visits[node.ID]})
				ctx.Emit(core.EventNodeFinish, map[string]any{
					"flow": def.Name, "node": node.ID, "status": TraceError,
					"message": classified.Message, "routedTo": node.OnErrorNext,
				})
				errVal := map[string]any{"code": string(classified.Code), "message": classified.Message}
				ctx.State["__error_"+node.ID] = errVal
				ctx.Outputs[node.ID] = map[string]any{"error": errVal}
				prev = ctx.Outputs[node.ID]
				ctx.State["__prev"] = prev
				currentID = node.OnErrorNext
				e.notifyComplete(ctx, node.ID, node.OnErrorNext, prev, visits)
				continue
			}
			failure = &RunError{
				Code:    string(core.CodeFlowNodeFailed),
				Message: fmt.Sprintf("flow %q failed at node %q: %s", def.Name, node.ID, classified.Message),
			}
			status = "failed"
			ctx.Emit(core.EventRunError, map[string]any{
				"flow": def.Name, "node": node.ID, "code": failure.Code, "message": failure.Message,
			})
			break
		}

		ctx.Outputs[node.ID] = output
		prev = output
		ctx.State["__prev"] = prev
		trace = append(trace, TraceEntry{
			NodeID: node.ID, Kind: node.Kind, Status: TraceOK, DurationMs: duration.Milliseconds(), Visits: visits[node.ID],
		})
		finishEv := map[string]any{
			"flow": def.Name, "node": node.ID, "status": TraceOK,
			"durationMs": duration.Milliseconds(), "visits": visits[node.ID],
		}
		// Outputs[nodeID] is overwritten on every visit, so a loop's earlier
		// iterations are unrecoverable from the final result. Carrying the
		// per-visit snapshot lets a viewer show what each round actually produced
		// instead of only the last one.
		if snap, ok := snapshotJSON(output, maxEventOutputBytes); ok {
			finishEv["output"] = snap
		}
		ctx.Emit(core.EventNodeFinish, finishEv)
		next := nextOverride
		if next == "" {
			next, _ = e.successor(node, output, ctx)
		}
		// Checkpoint with the successor already resolved: a resume must not
		// re-run a non-idempotent node just to rediscover where it went.
		e.notifyComplete(ctx, node.ID, next, output, visits)

		if next == "" {
			break
		}
		if next != node.ID {
			ctx.Emit(core.EventFlowEdge, map[string]any{"flow": def.Name, "from": node.ID, "to": next})
		}
		currentID = next
	}

	result := &RunResult{
		RunID:      in.RunID,
		Flow:       flowName,
		Status:     status,
		Outputs:    ctx.Outputs,
		Trace:      trace,
		DurationMs: time.Since(started).Milliseconds(),
		Error:      failure,
	}
	if last, ok := result.LastOutput(); ok {
		result.Result = last
	}
	return result, nil
}

func (e *Executor) notifyComplete(ctx *Context, nodeID, next string, output any, visits map[string]int) {
	if e.OnNodeComplete == nil {
		return
	}
	e.OnNodeComplete(ctx, nodeID, next, output, visits, ctx.Outputs)
}

func findNode(def *Definition, id string) *Node {
	for _, n := range def.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// successor resolves the next node id.
func (e *Executor) successor(node *Node, output any, ctx *Context) (string, bool) {
	if node.NextFunc != nil {
		return node.NextFunc(output, ctx), true
	}
	return node.Next, node.Next != ""
}

// runNode executes one node with retry and timeout.
func (e *Executor) runNode(ctx *Context, def *Definition, node *Node, prev any) (any, string, error) {
	policy := core.DefaultRetry()
	if def.Retry != nil {
		policy = *def.Retry
	}
	if node.Retry != nil {
		policy = *node.Retry
	}
	timeout := e.DefaultTimeout
	if node.Timeout > 0 {
		timeout = time.Duration(node.Timeout)
	}

	var output any
	var nextOverride string
	err := core.WithRetry(ctx.Ctx, policy, func(attempt int) error {
		var runErr error
		output, nextOverride, runErr = e.runOnce(ctx, def, node, prev, timeout)
		if runErr != nil {
			return runErr
		}
		return nil
	}, core.RetryHooks{OnRetry: func(attempt int, err error, delay time.Duration) {
		ctx.Emit(core.EventLog, map[string]any{
			"level": "warn", "msg": "node retry", "node": node.ID, "attempt": attempt, "delayMs": delay.Milliseconds(),
		})
	}})
	return output, nextOverride, err
}

func (e *Executor) runOnce(ctx *Context, def *Definition, node *Node, prev any, timeout time.Duration) (any, string, error) {
	var output any
	var nextOverride string
	var innerErr error

	err := core.WithTimeout(ctx.Ctx, timeout, "flow node "+node.ID, func(tctx context.Context) error {
		childCtx := *ctx
		childCtx.Ctx = tctx
		// Node-level opt-in, inherited by nested bodies through the copy above.
		childCtx.AllowMissingRefs = ctx.AllowMissingRefs || node.AllowMissingRefs

		switch node.Kind {
		case KindParallel:
			output, innerErr = e.runParallel(&childCtx, def, node, prev)
		case KindMap:
			output, innerErr = e.runMap(&childCtx, def, node, prev)
		case KindLoop:
			output, innerErr = e.runLoop(&childCtx, def, node, prev)
		case KindApproval:
			output, nextOverride, innerErr = e.runApproval(&childCtx, node)
		case KindChoose:
			output, innerErr = node.Run(&childCtx)
		case KindSubflow:
			output, innerErr = e.runSubflow(&childCtx, node)
		case KindBranch:
			// A branch node's Run returns the id of the chosen successor.
			var target any
			target, innerErr = node.Run(&childCtx)
			if innerErr == nil {
				output = target
				if s, ok := target.(string); ok {
					nextOverride = s
				}
				childCtx.Emit(core.EventFlowBranch, map[string]any{"node": node.ID, "to": nextOverride})
			}
		default:
			output, innerErr = node.Run(&childCtx)
		}
		if innerErr != nil {
			return innerErr
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return output, nextOverride, nil
}

// runSubflow executes another registered flow inline, sharing state and the
// parent's executors so nested flows behave like blocks rather than isolates.
func (e *Executor) runSubflow(ctx *Context, node *Node) (any, error) {
	def, err := e.registry.Get(node.Flow)
	if err != nil {
		return nil, core.From(err, core.CodeFlowNodeFailed, "subflow node %q", node.ID)
	}
	input := ctx.Input
	if node.SubInput != nil {
		rendered, missing := RenderValue(node.SubInput(ctx), ScopeOf(ctx))
		if mErr := AssertNoMissing(missing, fmt.Sprintf("subflow node %q input", node.ID)); mErr != nil {
			return nil, mErr
		}
		if m, ok := rendered.(map[string]any); ok {
			input = m
		}
	}

	child := &Context{
		Ctx:       ctx.Ctx,
		RunID:     ctx.RunID + ":" + node.ID,
		Input:     input,
		Outputs:   map[string]any{},
		State:     ctx.State,
		Logger:    ctx.Logger,
		Events:    ctx.Events,
		Config:    ctx.Config,
		CallAgent: ctx.CallAgent,
		CallTool:  ctx.CallTool,
		Approve:   ctx.Approve,
		Choose:    ctx.Choose,
	}
	res, err := e.Run(child, def.Name, RunInput{RunID: child.RunID, Input: input})
	if err != nil {
		return nil, err
	}
	if res.Status != "completed" {
		msg := "unknown"
		if res.Error != nil {
			msg = res.Error.Message
		}
		return nil, core.NewError(core.CodeFlowNodeFailed,
			"subflow %q (node %q) failed: %s", node.Flow, node.ID, msg)
	}
	return res.Result, nil
}

// runParallel executes the branches concurrently. Mode "all" fails when any
// branch fails; "any" succeeds when at least one does.
func (e *Executor) runParallel(ctx *Context, def *Definition, node *Node, prev any) (any, error) {
	// Collect through a channel instead of a shared slice. Writing results[i]
	// from each goroutine is race-free (disjoint indices), but that is not
	// visible to a reader or a static analyzer, which flags it every run.
	type branchResult struct {
		index  int
		id     string
		output any
		err    error
	}
	done := make(chan branchResult, len(node.Branches))

	var wg sync.WaitGroup
	for i, branch := range node.Branches {
		wg.Add(1)
		go func(i int, branch *Node) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					done <- branchResult{index: i, id: branch.ID, err: core.NewError(core.CodeFlowNodeFailed, "branch %q panicked: %v", branch.ID, r)}
				}
			}()
			out, _, err := e.runNode(ctx, def, branch, prev)
			done <- branchResult{index: i, id: branch.ID, output: out, err: err}
		}(i, branch)
	}
	wg.Wait()
	close(done)

	// Restore declaration order so failures are reported deterministically.
	results := make([]branchResult, len(node.Branches))
	for r := range done {
		results[r.index] = r
	}

	collected := map[string]any{}
	var failures []string
	for _, r := range results {
		if r.err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", r.id, r.err))
			continue
		}
		collected[r.id] = r.output
		// Branch outputs are addressable by their own ids downstream.
		ctx.Outputs[r.id] = r.output
	}

	mode := node.Mode
	if mode == "" {
		mode = "all"
	}
	if mode == "all" && len(failures) > 0 {
		return nil, core.NewError(core.CodeFlowNodeFailed,
			"parallel node %q: %d branch(es) failed: %s", node.ID, len(failures), joinStrings(failures, "; ")).
			WithDetails(map[string]any{"node": node.ID})
	}
	if len(failures) == len(results) {
		return nil, core.NewError(core.CodeFlowNodeFailed,
			"parallel node %q: every branch failed: %s", node.ID, joinStrings(failures, "; "))
	}
	return collected, nil
}

// runMap applies the body to every item, bounded by Concurrency.
func (e *Executor) runMap(ctx *Context, def *Definition, node *Node, prev any) (any, error) {
	if node.Items == nil {
		return nil, core.NewError(core.CodeFlowNodeFailed, "map node %q has no items function", node.ID)
	}
	items := node.Items(ctx)
	results := make([]any, len(items))
	errorsByIndex := make([]error, len(items))

	concurrency := node.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(items) {
		concurrency = len(items)
	}

	var mu sync.Mutex
	next := 0
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= len(items) {
					return
				}
				child := *ctx
				child.Items = items[i]
				child.Index = i
				child.State = copyState(ctx.State)
				child.State["__item"] = items[i]
				child.State["__index"] = i
				child.State["__prev"] = items[i]

				out, _, err := e.runNode(&child, def, node.Body, items[i])
				results[i] = out
				errorsByIndex[i] = err
			}
		}()
	}
	wg.Wait()

	var failures []string
	for i, err := range errorsByIndex {
		if err != nil {
			failures = append(failures, fmt.Sprintf("[%d]: %v", i, err))
		}
	}
	if len(failures) > 0 {
		return nil, core.NewError(core.CodeFlowNodeFailed,
			"map node %q: %d item(s) failed: %s", node.ID, len(failures), joinStrings(failures, "; "))
	}
	return results, nil
}

// runLoop repeats the body while While returns true, bounded by MaxIterations.
func (e *Executor) runLoop(ctx *Context, def *Definition, node *Node, prev any) (any, error) {
	max := node.MaxIterations
	if max <= 0 {
		max = 10
	}
	last := prev
	for i := 0; i < max; i++ {
		child := *ctx
		child.Index = i
		child.State = copyState(ctx.State)
		child.State["__index"] = i
		child.State["__prev"] = last

		out, _, err := e.runNode(&child, def, node.Body, last)
		if err != nil {
			return nil, err
		}
		// The body works on a copy so iterations cannot corrupt the outer scope.
		// But a loop whose body accumulates state (`state.n + 1`) must see that
		// accumulation in the NEXT iteration and in While — otherwise a
		// declarative `while: state.n < 3` can never advance past 1. Adopt the
		// body's state before deciding whether to continue.
		for k, v := range child.State {
			ctx.State[k] = v
		}
		last = out
		if node.While != nil && !node.While(last, ctx) {
			return last, nil
		}
	}
	return last, nil
}

// runApproval gates the flow on a human decision.
func (e *Executor) runApproval(ctx *Context, node *Node) (any, string, error) {
	if ctx.Approve == nil {
		return nil, "", core.NewError(core.CodeFlowNodeFailed,
			"node %q needs a human approver but none is configured", node.ID)
	}
	// The question is a template. Without rendering, an approval gate can only
	// show static text, so the approver cannot see WHICH PR or WHICH verdict they
	// are approving — which defeats the purpose of the gate.
	question, missing := RenderTemplate(node.Question, ScopeOf(ctx))
	if err := assertRefs(ctx, missing, fmt.Sprintf("approval node %q question", node.ID)); err != nil {
		return nil, "", err
	}

	ctx.Emit(core.EventApprovalReq, map[string]any{"node": node.ID, "question": question})
	approved, err := ctx.Approve(ctx.Ctx, question)
	if err != nil {
		return nil, "", core.From(err, core.CodeFlowNodeFailed, "approval for node %q failed", node.ID)
	}
	ctx.Emit(core.EventApprovalRes, map[string]any{"node": node.ID, "approved": approved})

	if !approved {
		if node.OnDeny != "" {
			return map[string]any{"approved": false}, node.OnDeny, nil
		}
		return nil, "", core.NewError(core.CodeFlowNodeFailed, "human denied at node %q", node.ID)
	}
	return map[string]any{"approved": true}, "", nil
}

func copyState(state map[string]any) map[string]any {
	out := make(map[string]any, len(state)+2)
	for k, v := range state {
		out[k] = v
	}
	return out
}

func joinStrings(items []string, sep string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}

// maxEventOutputBytes bounds how much of a node's output travels in an event.
//
// Events are streamed over SSE and buffered for replay, so an unbounded payload
// would make a large tool result dominate the stream. The cap is generous enough
// to show loop decisions (which are usually small objects) and truncates the
// rest with a marker rather than silently dropping it.
const maxEventOutputBytes = 2048

// snapshotJSON renders a node output for an event, capped and JSON-safe.
func snapshotJSON(v any, limit int) (any, bool) {
	if v == nil {
		return nil, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		// Not serialisable (e.g. a channel): report the type instead of failing
		// the node. The trace is diagnostics, not control flow.
		return map[string]any{"_unserializable": fmt.Sprintf("%T", v)}, true
	}
	if len(b) > limit {
		return map[string]any{
			"_truncated": true,
			"_bytes":     len(b),
			"_preview":   string(b[:limit]),
		}, true
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return string(b), true
	}
	return out, true
}
