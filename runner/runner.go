package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/memory"
	"github.com/enterprise/agentloop/model"
	"github.com/enterprise/agentloop/tool"
)

// Router is the model access the runner needs.
type Router interface {
	Complete(req model.Request, opts model.RouteOptions) (*model.RouteResult, error)
}

// Runner executes the tool loop for one agent.
//
// One run = N turns. A turn = one model call, then zero or more tool calls. All
// cleverness lives in the model; all safety lives in the layers around it.
type Runner struct {
	opts   Options
	router Router
	chain  func(modelID string) []config.Model
}

// New builds a Runner.
func New(opts Options, router Router) *Runner {
	if opts.Logger == nil {
		opts.Logger = core.NopLogger{}
	}
	if opts.MaxToolOutputChars <= 0 {
		opts.MaxToolOutputChars = opts.Policy.MaxOutputChars
	}
	if opts.MaxToolOutputChars <= 0 {
		opts.MaxToolOutputChars = 8_000
	}
	return &Runner{opts: opts, router: router}
}

// SetModelChain supplies the fallback resolver used for warm-up checks.
func (r *Runner) SetModelChain(fn func(modelID string) []config.Model) { r.chain = fn }

// Run executes the loop until completion, budget exhaustion, cancellation or error.
func (r *Runner) Run(ctx context.Context, runID string, input Input) *Result {
	started := time.Now()
	events := r.opts.Events
	logger := r.opts.Logger

	limits := r.opts.Budget
	if input.MaxTurns > 0 {
		limits.MaxTurns = input.MaxTurns
	}
	budget := NewBudget(limits, time.Now)

	systemPrompt := r.opts.SystemPrompt
	if input.AdditionalInstructions != "" {
		if systemPrompt != "" {
			systemPrompt += "\n\n" + input.AdditionalInstructions
		} else {
			systemPrompt = input.AdditionalInstructions
		}
	}
	conv := memory.NewConversation(memory.ConversationOptions{
		SystemPrompt: systemPrompt,
		Compaction:   r.opts.Compact,
	})

	state := map[string]any{}
	toolCalls := []ToolCallRecord{}
	repeat := NewRepeatDetector(r.opts.RepeatToolLimit)

	var structured any
	status := StatusCompleted
	var failure *ResultError
	turn := 0

	emit := func(t core.EventType, data map[string]any) {
		if events == nil {
			return
		}
		turnArg := -1
		if turn > 0 {
			turnArg = turn
		}
		events.Emit(t, turnArg, data)
	}

	emit(core.EventRunStart, map[string]any{
		"agentId":     r.opts.AgentID,
		"model":       r.opts.Model,
		"inputLength": len(input.Message),
	})

	// The whole loop is inside this func so an input guardrail block produces a
	// normal failed Result instead of an exception the caller must special-case.
	runErr := func() error {
		text := input.Message
		if r.opts.Guardrails != nil {
			res, err := r.opts.Guardrails.Run(ctx, GuardrailSubject{
				Stage: config.StageInput,
				Text:  text,
				Meta:  map[string]any{"runId": runID, "agentId": r.opts.AgentID},
			})
			if err != nil {
				return err
			}
			text = res.Text
		}
		conv.AddUser(text)

		specs := r.buildToolSpecs()
		logger.Debug("tools exposed", map[string]any{"count": len(specs)})

		for {
			if err := budget.ThrowIfExceeded(); err != nil {
				return err
			}
			for _, dim := range budget.NewlyNearLimit() {
				emit(core.EventBudgetWarn, map[string]any{"dimension": dim, "state": budget.State()})
			}

			turn++
			budget.AddTurn()
			if err := ctx.Err(); err != nil {
				return core.AbortError("run")
			}
			emit(core.EventTurnStart, map[string]any{"turn": turn, "messages": len(conv.Messages())})

			if result, err := conv.MaybeCompact(false); err == nil && result != nil {
				emit(core.EventLog, map[string]any{
					"level":           "info",
					"msg":             "context compacted",
					"droppedSegments": result.DroppedSegments,
					"savedTokens":     result.SavedTokens,
				})
			}

			messages := conv.BuildRequestMessages()
			emit(core.EventModelRequest, map[string]any{
				"model":    r.opts.Model,
				"messages": len(messages),
				"tools":    len(specs),
			})

			req := model.Request{
				Messages:    messages,
				Tools:       specs,
				Temperature: r.opts.Temperature,
			}
			if r.opts.MaxOutputTokens != nil {
				req.MaxTokens = *r.opts.MaxOutputTokens
			}

			route, err := r.completeWithEvents(ctx, req, emit)
			if err != nil {
				return err
			}

			resp := route.Response
			conv.RecordUsage(resp.Usage, route.CostUSD)
			budget.AddUsage(resp.Usage, route.CostUSD)
			emit(core.EventModelResp, map[string]any{
				"model":         route.ModelID,
				"finishReason":  string(resp.FinishReason),
				"contentLength": len(resp.Content),
				"toolCalls":     len(resp.ToolCalls),
				"usage":         resp.Usage,
				"costUsd":       route.CostUSD,
				"latencyMs":     resp.LatencyMs,
			})

			conv.AddAssistant(resp.Content, resp.ToolCalls)

			if len(resp.ToolCalls) == 0 {
				emit(core.EventTurnFinish, map[string]any{"turn": turn, "reason": "no_tool_calls"})
				return nil
			}

			stopRequested := false
			for _, call := range resp.ToolCalls {
				if err := budget.ThrowIfExceeded(); err != nil {
					return err
				}
				budget.AddToolCall()

				callStarted := time.Now()
				emit(core.EventToolCall, map[string]any{
					"turn":   turn,
					"name":   call.Name,
					"callId": call.ID,
					"args":   truncateArgs(call.Arguments, 500),
				})

				outcome := r.executeOne(ctx, runID, turn, call, input.Inputs, state, repeat, conv, budget, emit, logger)
				if outcome.abort != nil {
					return outcome.abort
				}
				if outcome.stop {
					stopRequested = true
				}
				if outcome.structured != nil {
					structured = outcome.structured
				}
				if outcome.record != nil {
					rec := *outcome.record
					rec.DurationMs = time.Since(callStarted).Milliseconds()
					toolCalls = append(toolCalls, rec)
				}
			}

			if stopRequested {
				emit(core.EventTurnFinish, map[string]any{"turn": turn, "reason": "stop_requested"})
				return nil
			}
			emit(core.EventTurnFinish, map[string]any{"turn": turn, "reason": "tool_calls", "executed": len(resp.ToolCalls)})
		}
	}()

	output := lastAssistantContent(conv.Messages())
	if runErr != nil {
		code := core.CodeOf(runErr)
		if code == core.CodeAborted {
			status = StatusCancelled
		} else {
			status = StatusFailed
		}
		failure = &ResultError{Code: string(code), Message: runErr.Error()}
		if status == StatusFailed {
			emit(core.EventRunError, map[string]any{"code": string(code), "message": runErr.Error()})
		}
	} else if r.opts.Guardrails != nil {
		// Output guardrails only run on the success path: a failed run has no
		// answer worth inspecting.
		res, err := r.opts.Guardrails.Run(ctx, GuardrailSubject{
			Stage: config.StageOutput,
			Text:  output,
			Meta:  map[string]any{"runId": runID},
		})
		if err != nil {
			status = StatusFailed
			failure = &ResultError{Code: string(core.CodeOf(err)), Message: err.Error()}
		} else {
			output = res.Text
		}
	}

	result := &Result{
		RunID:      runID,
		AgentID:    r.opts.AgentID,
		Status:     status,
		Output:     output,
		Structured: structured,
		Turns:      budget.State().Turns,
		Usage:      conv.Usage(),
		CostUSD:    conv.CostUSD(),
		DurationMs: time.Since(started).Milliseconds(),
		ToolCalls:  toolCalls,
		Messages:   conv.BuildRequestMessages(),
		Error:      failure,
		Meta:       input.Meta,
	}

	if status == StatusFailed {
		emit(core.EventRunError, map[string]any{
			"status":     status,
			"turns":      result.Turns,
			"usage":      result.Usage,
			"costUsd":    result.CostUSD,
			"durationMs": result.DurationMs,
		})
	} else {
		emit(core.EventRunFinish, map[string]any{
			"status":     status,
			"turns":      result.Turns,
			"usage":      result.Usage,
			"costUsd":    result.CostUSD,
			"durationMs": result.DurationMs,
			"toolCalls":  len(result.ToolCalls),
		})
	}

	r.persist(runID, status, conv, result, failure, state, input)

	if status == StatusCancelled {
		logger.Warn("run cancelled", map[string]any{"runId": runID})
	} else if status == StatusFailed {
		logger.Error("run failed", map[string]any{"runId": runID, "code": failure.Code, "message": failure.Message})
	}
	return result
}

type oneOutcome struct {
	record     *ToolCallRecord
	structured any
	stop       bool
	// abort is set when the run must stop (cancellation). It is returned rather
	// than panicked so the caller stays in control of the loop.
	abort error
}

// executeOne handles policy, approval, repetition, guardrails, execution and
// post-processing for one tool call. It never returns an error: failures become
// model-visible tool results so the model can correct course.
func (r *Runner) executeOne(
	ctx context.Context,
	runID string,
	turn int,
	call model.ToolCall,
	inputs map[string]any,
	state map[string]any,
	repeat *RepeatDetector,
	conv *memory.Conversation,
	budget *Budget,
	emit func(core.EventType, map[string]any),
	logger core.Logger,
) oneOutcome {
	appendResult := func(content string, isError bool) string {
		capped := capString(content, r.opts.MaxToolOutputChars)
		conv.AddToolResult(call.ID, call.Name, capped)
		return capped
	}

	decision := EvaluatePolicy(r.opts.Policy, call.Name)
	switch {
	case !decision.Allowed && !decision.NeedsApproval:
		content := appendResult(fmt.Sprintf("Tool %q is not permitted: %s. Do not retry this tool.", call.Name, decision.Reason), true)
		emit(core.EventToolDenied, map[string]any{"turn": turn, "name": call.Name, "reason": decision.Reason})
		return oneOutcome{record: &ToolCallRecord{
			Turn: turn, CallID: call.ID, Name: call.Name, Args: call.Arguments, Result: content, IsError: true, Denied: true,
		}}

	case decision.NeedsApproval:
		approved := r.requestApproval(ctx, runID, turn, call, decision.Reason, emit)
		if !approved {
			content := appendResult(fmt.Sprintf("Human denied permission to run %q.", call.Name), true)
			return oneOutcome{record: &ToolCallRecord{
				Turn: turn, CallID: call.ID, Name: call.Name, Args: call.Arguments, Result: content, IsError: true, Denied: true,
			}}
		}
	}

	if repeat.Observe(call.Name, call.Arguments) {
		content := appendResult(fmt.Sprintf(
			"You have called %q with identical arguments too many times. Stop repeating and either use a different approach or call finish.", call.Name), true)
		emit(core.EventLog, map[string]any{"level": "warn", "msg": "repeat tool call detected", "tool": call.Name})
		return oneOutcome{record: &ToolCallRecord{
			Turn: turn, CallID: call.ID, Name: call.Name, Args: call.Arguments, Result: content, IsError: true,
		}}
	}

	args := call.Arguments
	if r.opts.Guardrails != nil {
		raw, err := json.Marshal(args)
		if err == nil {
			res, gerr := r.opts.Guardrails.Run(ctx, GuardrailSubject{
				Stage:    config.StagePreTool,
				Text:     string(raw),
				ToolName: call.Name,
				Meta:     map[string]any{"runId": runID, "turn": turn},
			})
			if gerr != nil {
				content := appendResult(gerr.Error(), true)
				emit(core.EventToolError, map[string]any{"turn": turn, "name": call.Name, "code": string(core.CodeOf(gerr))})
				return oneOutcome{record: &ToolCallRecord{
					Turn: turn, CallID: call.ID, Name: call.Name, Args: call.Arguments, Result: content, IsError: true,
				}}
			}
			if res.Text != string(raw) {
				if parsed := model.SafeParseJSON(res.Text); len(parsed) > 0 {
					args = parsed
				}
			}
		}
	}

	toolDef, err := r.opts.Tools.Get(call.Name)
	if err != nil {
		content := appendResult(err.Error(), true)
		emit(core.EventToolError, map[string]any{"turn": turn, "name": call.Name, "code": string(core.CodeToolNotFound)})
		return oneOutcome{record: &ToolCallRecord{
			Turn: turn, CallID: call.ID, Name: call.Name, Args: args, Result: content, IsError: true,
		}}
	}

	timeout := r.opts.Policy.Timeouts[call.Name].Duration
	if timeout <= 0 && toolDef.Timeout > 0 {
		timeout = time.Duration(toolDef.Timeout)
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	toolCtx := &tool.Context{
		RunID:   runID,
		AgentID: r.opts.AgentID,
		Turn:    turn,
		Logger:  logger,
		Events:  r.opts.Events,
		State:   state,
		Config:  r.opts.Config,
		Inputs:  inputs,
	}
	toolCtx.Ctx = ctx
	if r.opts.Approvals != nil {
		toolCtx.RequestApproval = func(req tool.ApprovalRequest) (bool, error) {
			return r.opts.Approvals(ctx, ApprovalRequest{
				RunID: runID, ToolName: req.ToolName, Args: req.Args, Reason: req.Reason, Turn: turn,
			})
		}
	}

	var res tool.Result
	runErr := core.WithTimeout(ctx, timeout, "tool "+call.Name, func(tctx context.Context) error {
		toolCtx.Ctx = tctx
		out, callErr := toolDef.Execute(toolCtx, args)
		if callErr != nil {
			return callErr
		}
		res = out
		return nil
	})

	if runErr != nil {
		if core.IsAborted(runErr) {
			// A cancelled run must stop, not be retried by the model.
			return oneOutcome{abort: runErr}
		}
		classified := core.From(runErr, core.CodeToolExecutionError, "tool %q failed", call.Name)
		content := appendResult(fmt.Sprintf("Tool error (%s): %s", classified.Code, classified.Message), true)
		emit(core.EventToolError, map[string]any{
			"turn": turn, "name": call.Name, "code": string(classified.Code), "message": classified.Message,
		})
		return oneOutcome{record: &ToolCallRecord{
			Turn: turn, CallID: call.ID, Name: call.Name, Args: args, Result: content, IsError: true,
		}}
	}

	if res.CostUSD > 0 {
		budget.AddUsage(model.Usage{}, res.CostUSD)
	}

	content := res.Content
	if r.opts.Guardrails != nil {
		post, gerr := r.opts.Guardrails.Run(ctx, GuardrailSubject{
			Stage:    config.StagePostTool,
			Text:     content,
			ToolName: call.Name,
			Meta:     map[string]any{"runId": runID, "turn": turn},
		})
		if gerr == nil {
			content = post.Text
		}
	}
	capped := appendResult(content, res.IsError)

	emit(core.EventToolResult, map[string]any{
		"turn": turn, "name": call.Name, "isError": res.IsError, "resultLength": len(capped),
	})

	outcome := oneOutcome{record: &ToolCallRecord{
		Turn: turn, CallID: call.ID, Name: call.Name, Args: args, Result: capped, IsError: res.IsError, Data: res.Data,
	}}
	if res.StopRun {
		outcome.stop = true
	}
	if call.Name == "finish" && res.Data != nil {
		// Normalise to a JSON-shaped value so callers can index into it
		// uniformly, regardless of the Go type the tool chose for its payload.
		outcome.structured = jsonShape(res.Data)
	}
	return outcome
}

func (r *Runner) requestApproval(ctx context.Context, runID string, turn int, call model.ToolCall, reason string, emit func(core.EventType, map[string]any)) bool {
	emit(core.EventApprovalReq, map[string]any{"toolName": call.Name, "reason": reason})
	if r.opts.Approvals == nil {
		r.opts.Logger.Warn("tool requires approval but no approver configured; denying", map[string]any{"tool": call.Name})
		return false
	}
	approved, err := r.opts.Approvals(ctx, ApprovalRequest{
		RunID: runID, ToolName: call.Name, Args: call.Arguments, Reason: reason, Turn: turn,
	})
	if err != nil {
		r.opts.Logger.Error("approval handler failed", map[string]any{"error": err.Error()})
		approved = false
	}
	emit(core.EventApprovalRes, map[string]any{"toolName": call.Name, "approved": approved})
	return approved
}

func (r *Runner) completeWithEvents(ctx context.Context, req model.Request, emit func(core.EventType, map[string]any)) (*model.RouteResult, error) {
	m, err := r.modelFor(req)
	if err != nil {
		return nil, err
	}
	req.Model = m

	return r.router.Complete(req, model.RouteOptions{
		Ctx:           ctx,
		Retry:         r.opts.Retry,
		AllowFallback: true,
		Hooks: model.RouteHooks{
			OnRetry: func(modelID string, attempt int, delay time.Duration, rerr error) {
				emit(core.EventModelRetry, map[string]any{
					"model": modelID, "attempt": attempt, "delayMs": delay.Milliseconds(), "error": rerr.Error(),
				})
			},
			OnFallback: func(from, to string, ferr error) {
				emit(core.EventModelRetry, map[string]any{
					"fallbackFrom": from, "fallbackTo": to, "error": errorString(ferr),
				})
			},
		},
	})
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (r *Runner) persist(runID, status string, conv *memory.Conversation, result *Result, failure *ResultError, state map[string]any, input Input) {
	if r.opts.Store == nil {
		return
	}
	snap := &memory.Snapshot{
		Version:   1,
		RunID:     runID,
		AgentID:   r.opts.AgentID,
		Status:    status,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Messages:  conv.Messages(),
		Turns:     result.Turns,
		Usage:     result.Usage,
		CostUSD:   result.CostUSD,
		State:     state,
		Result:    result.Structured,
		Meta:      input.Meta,
	}
	if failure != nil {
		snap.Error = &memory.SnapshotError{Code: failure.Code, Message: failure.Message}
	}
	if err := r.opts.Store.Save(snap); err != nil {
		r.opts.Logger.Warn("failed to persist snapshot", map[string]any{"runId": runID, "error": err.Error()})
	}
}

func (r *Runner) buildToolSpecs() []model.ToolSpec {
	names := VisibleToolNames(r.opts.Policy, r.opts.Tools.Names())
	if len(r.opts.ToolNames) > 0 {
		allowed := map[string]struct{}{}
		for _, n := range names {
			allowed[n] = struct{}{}
		}
		filtered := make([]string, 0, len(r.opts.ToolNames))
		for _, n := range r.opts.ToolNames {
			if _, ok := allowed[n]; ok {
				filtered = append(filtered, n)
			}
		}
		names = filtered
	}

	specs := make([]model.ToolSpec, 0, len(names))
	for _, name := range names {
		def, err := r.opts.Tools.Get(name)
		if err != nil {
			continue
		}
		specs = append(specs, model.ToolSpec{
			Name:        def.Name,
			Description: def.Description,
			Parameters:  def.Schema,
		})
	}
	return specs
}

// modelFor resolves the model definition through the supplied chain resolver.
func (r *Runner) modelFor(req model.Request) (config.Model, error) {
	if r.chain != nil {
		chain := r.chain(r.opts.Model)
		if len(chain) > 0 {
			return chain[0], nil
		}
	}
	if req.Model.ID != "" {
		return req.Model, nil
	}
	return config.Model{}, core.NewError(core.CodeConfigInvalid, "no model resolved for agent %q", r.opts.AgentID)
}

func lastAssistantContent(messages []model.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == model.RoleAssistant {
			return messages[i].Content
		}
	}
	return ""
}

// jsonShape converts an arbitrary Go value into plain map/slice/scalar form.
// Falls back to the original value when it is not JSON-serialisable.
func jsonShape(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
}

func capString(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n... [truncated %d chars]", len(s)-max)
}

func truncateArgs(args map[string]any, max int) map[string]any {
	if max <= 0 {
		max = 500
	}
	b, err := json.Marshal(args)
	if err != nil || len(b) <= max {
		return args
	}
	return map[string]any{"_truncated": string(b[:max]) + "..."}
}
