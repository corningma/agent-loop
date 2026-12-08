package flow

import (
	"fmt"
	"strings"

	"github.com/enterprise/agentloop/core"
)

// AgentNode calls an agent and stores a projection of its result.
//
// The prompt is a template; unresolved references fail the node so prompt drift
// is loud instead of silent.
func AgentNode(id, agentID, prompt string) *Node {
	return &Node{
		ID:   id,
		Kind: KindAgent,
		Run: func(ctx *Context) (any, error) {
			if ctx.CallAgent == nil {
				return nil, core.NewError(core.CodeFlowNodeFailed, "agent executor not wired for node %q", id)
			}
			scope := ScopeOf(ctx)
			rendered, missing := RenderTemplate(prompt, scope)
			if err := assertRefs(ctx, missing, fmt.Sprintf("node %q prompt", id)); err != nil {
				return nil, err
			}
			res, err := ctx.CallAgent(ctx.Ctx, agentID, rendered, ctx.Input)
			if err != nil {
				return nil, err
			}
			if res.Status != "completed" {
				msg := "unknown"
				var code string
				if res.Error != nil {
					msg = res.Error.Message
					code = res.Error.Code
				}
				return nil, core.NewError(core.CodeFlowNodeFailed,
					"agent %q in node %q finished with status %s: %s", agentID, id, res.Status, msg).
					WithRetryable(true).
					WithDetails(map[string]any{"node": id, "agent": agentID, "agentCode": code})
			}
			if res.Structured != nil {
				return res.Structured, nil
			}
			return res.Output, nil
		},
	}
}

// ToolNode calls a tool directly, with no LLM round trip. Arguments are templated.
func ToolNode(id, toolName string, args map[string]any) *Node {
	return &Node{
		ID:   id,
		Kind: KindTool,
		Run: func(ctx *Context) (any, error) {
			if ctx.CallTool == nil {
				return nil, core.NewError(core.CodeFlowNodeFailed, "tool executor not wired for node %q", id)
			}
			rendered := map[string]any{}
			if args != nil {
				out, missing := RenderValue(args, ScopeOf(ctx))
				if err := assertRefs(ctx, missing, fmt.Sprintf("node %q args", id)); err != nil {
					return nil, err
				}
				renamed, ok := out.(map[string]any)
				if !ok {
					return nil, core.NewError(core.CodeFlowNodeFailed, "node %q args did not render to an object", id)
				}
				rendered = renamed
			}
			data, content, err := ctx.CallTool(ctx.Ctx, toolName, rendered)
			if err != nil {
				return nil, err
			}
			if data != nil {
				return data, nil
			}
			return content, nil
		},
	}
}

// TransformNode runs deterministic logic. Use it for normalisation, validation
// and business rules: anything that does not need an LLM.
func TransformNode(id string, fn func(prev any, ctx *Context) (any, error)) *Node {
	return &Node{
		ID:   id,
		Kind: KindTransform,
		Run: func(ctx *Context) (any, error) {
			prev, _ := ctx.Previous()
			return fn(prev, ctx)
		},
	}
}

// Route is one branch option.
type Route struct {
	// To is the successor node id.
	To string
	// When is evaluated in order; the first true route wins.
	When func(prev any, ctx *Context) bool
}

// BranchNode routes control flow. It must not declare Next.
func BranchNode(id string, routes []Route, elseTo string) *Node {
	return &Node{
		ID:   id,
		Kind: KindBranch,
		Run: func(ctx *Context) (any, error) {
			prev, _ := ctx.Previous()
			for _, r := range routes {
				if r.When != nil && r.When(prev, ctx) {
					return r.To, nil
				}
			}
			if elseTo == "" {
				return nil, core.NewError(core.CodeFlowNodeFailed, "branch node %q matched no route and has no else", id)
			}
			return elseTo, nil
		},
	}
}

// ParallelNode runs branches concurrently. Mode is "all" (default) or "any".
func ParallelNode(id string, mode string, branches ...*Node) *Node {
	return &Node{ID: id, Kind: KindParallel, Mode: mode, Branches: branches}
}

// ApprovalNode gates the flow on a human decision. onDeny may be a node id or ""
// (which fails the flow).
func ApprovalNode(id, question, onDeny string) *Node {
	return &Node{ID: id, Kind: KindApproval, Question: question, OnDeny: onDeny}
}

// MapNode runs body for each item produced by items.
func MapNode(id string, items func(ctx *Context) []any, body *Node, concurrency int) *Node {
	return &Node{ID: id, Kind: KindMap, Items: items, Body: body, Concurrency: concurrency}
}

// LoopNode repeats body while next returns true, bounded by maxIterations.
func LoopNode(id string, maxIterations int, next func(last any, ctx *Context) bool, body *Node) *Node {
	return &Node{ID: id, Kind: KindLoop, MaxIterations: maxIterations, While: next, Body: body}
}

// SubflowNode delegates to another flow. The subflow shares the parent's state
// and output namespace so it behaves like an inline block.
func SubflowNode(id, flowName string, buildInput func(ctx *Context) map[string]any) *Node {
	return &Node{ID: id, Kind: KindSubflow, Flow: flowName, SubInput: buildInput}
}

// Seq chains static Next pointers across a slice of nodes, returning them so
// callers can write `nodes := flow.Seq(a, b, c)` and still terminate with c.
func Seq(nodes ...*Node) []*Node {
	for i := 0; i < len(nodes)-1; i++ {
		if nodes[i].Next == "" && nodes[i].Kind != KindBranch {
			nodes[i].Next = nodes[i+1].ID
		}
	}
	return nodes
}

// ScopeOf builds the template scope for a context.
func ScopeOf(ctx *Context) TemplateScope {
	extra := map[string]any{}
	if v, ok := ctx.State["__item"]; ok {
		extra["item"] = v
	}
	if v, ok := ctx.State["__index"]; ok {
		extra["index"] = v
	}
	if v, ok := ctx.State["__prev"]; ok {
		extra["prev"] = v
	}
	return TemplateScope{Input: ctx.Input, Outputs: ctx.Outputs, State: ctx.State, Extra: extra}
}

// StdRemap executes a subflow definition inline, inheriting the parent context.
// Used by the runtime for SubflowNode support.
func StdRemap(parent *Context, def *Definition, registry *Registry, input map[string]any) (*RunResult, error) {
	ex := NewExecutor(registry)
	child := &Context{
		Ctx:       parent.Ctx,
		Input:     input,
		Outputs:   map[string]any{},
		State:     parent.State,
		Logger:    parent.Logger,
		Events:    parent.Events,
		Config:    parent.Config,
		CallAgent: parent.CallAgent,
		CallTool:  parent.CallTool,
		Approve:   parent.Approve,
		Choose:    parent.Choose,
	}
	return ex.Run(child, def.Name, RunInput{RunID: parent.RunID + ":" + def.Name, Input: input})
}

// assertRefs turns unresolved template references into a node failure, unless
// the node opted into tolerant rendering.
//
// Tolerant mode exists for declarative pipelines: their graph is data, a node
// guarded by `when:` may never run, and a reference to its output is then
// legitimately absent. Go-authored flows keep the strict behaviour.
func assertRefs(ctx *Context, missing []string, where string) error {
	if len(missing) == 0 {
		return nil
	}
	if ctx != nil && ctx.AllowMissingRefs {
		ctx.Emit(core.EventLog, map[string]any{
			"level": "warn", "msg": "unresolved template references rendered as empty",
			"where": where, "missing": missing,
		})
		return nil
	}
	return AssertNoMissing(missing, where)
}

// ChooseNode asks a human to pick one option and stores the picked value.
//
// Unlike ApprovalNode it returns a *value*, not a boolean: selecting "G1234" or
// "hotel-a" is a decision about a payload, and forcing that through a yes/no
// gate would lose the payload. options is resolved at run time so the candidate
// list can come from an upstream query node.
//
// save names the state key the picked value lands in, so following nodes read
// ${state.transport} rather than digging through this node's output.
func ChooseNode(id, question, save string, options func(ctx *Context) []Choice, fallback string) *Node {
	// n is declared before the literal so the Run closure can read back the
	// fields set on the returned node (Notice in particular). A struct literal
	// cannot refer to itself.
	var n *Node
	n = &Node{
		ID:       id,
		Kind:     KindChoose,
		Question: question,
		Save:     save,
		Options:  options,
		Default:  fallback,
		Run: func(ctx *Context) (any, error) {
			if ctx.Choose == nil {
				// No interactive channel: fall back to the configured default if
				// one exists, otherwise fail loudly. Silently picking the first
				// option would book a train the traveller never agreed to.
				if fallback != "" {
					if save != "" {
						ctx.State[save] = fallback
					}
					return map[string]any{"value": fallback, "source": "default"}, nil
				}
				return nil, core.NewError(core.CodeFlowNodeFailed,
					"choose node %q needs a chooser but none is configured", id)
			}
			var choices []Choice
			if options != nil {
				choices = options(ctx)
			}
			if len(choices) == 0 {
				if fallback != "" {
					if save != "" {
						ctx.State[save] = fallback
					}
					return map[string]any{"value": fallback, "source": "default"}, nil
				}
				return nil, core.NewError(core.CodeFlowNodeFailed,
					"choose node %q has no options to present", id)
			}

			// Render the question: an operator needs to see "去 A地" not
			// "去 ${state.destination}". Same template surface as approval nodes.
			rendered, missing := RenderTemplate(question, ScopeOf(ctx))
			if err := assertRefs(ctx, missing, fmt.Sprintf("choose node %q question", id)); err != nil {
				return nil, err
			}
			// Announce the prompt before blocking. A viewer needs the option list
			// to render pickable controls; without this event it can only show
			// "waiting", and the operator is left guessing what is on offer.
			opts := make([]map[string]any, 0, len(choices))
			for _, c := range choices {
				opts = append(opts, map[string]any{"value": c.Value, "label": c.Label})
			}
			ev := map[string]any{
				"node": id, "question": rendered, "options": opts, "save": save,
			}
			// A notice is a separate field, not part of the question: a UI styles
			// it differently, and appending it to the question made a repeat
			// prompt look identical to the first one.
			if n.Notice != "" {
				rendered, _ := RenderTemplate(n.Notice, ScopeOf(ctx))
				if trimmed := strings.TrimSpace(rendered); trimmed != "" {
					ev["notice"] = trimmed
				}
			}
			ctx.Emit(core.EventChoiceReq, ev)

			picked, err := ctx.Choose(ctx.Ctx, rendered, choices)
			if err != nil {
				// Include the cause in the message: the operator needs to read
				// "sms gateway unavailable", not just "chooser failed".
				return nil, core.NewError(core.CodeFlowNodeFailed,
					"choose node %q: chooser failed: %v", id, err)
			}
			if picked == "" && fallback != "" {
				picked = fallback
			}
			// Validate against the presented options: accepting an arbitrary string
			// would let a typo (or a stale UI) book something that was never shown.
			valid := false
			for _, c := range choices {
				if c.Value == picked {
					valid = true
					break
				}
			}
			if !valid {
				return nil, core.NewError(core.CodeFlowNodeFailed,
					"choose node %q: %q is not one of the %d presented options",
					id, picked, len(choices))
			}
			if save != "" {
				ctx.State[save] = picked
			}
			// Announce the answer so a viewer can collapse the controls and show
			// what was chosen (and who chose it, when the chooser says so).
			ctx.Emit(core.EventChoiceRes, map[string]any{
				"node": id, "value": picked,
			})
			return map[string]any{"value": picked, "source": "human"}, nil
		},
	}
	return n
}
