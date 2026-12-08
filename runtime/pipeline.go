package runtime

import (
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/expr"
	"github.com/enterprise/agentloop/flow"
)

// ---------------------------------------------------------------------------
// Pipeline 编译：config.Pipeline（声明式）→ flow.Definition（可执行）
//
// 为什么放在 runtime：
//   - config 不能 import flow（会形成 config ← flow 的反向依赖）
//   - flow 不能 import config（同理）
//   - runtime 已经同时依赖两者，是唯一的合法装配点
//
// 编译是纯函数：同样的 Pipeline 永远得到等价的定义，便于测试与调试。
// ---------------------------------------------------------------------------

// CompilePipeline turns a declarative pipeline into an executable flow.
//
// The three declarative capabilities map onto the flow primitives like this:
//
//	when:  <expr>          → Node.When       (skip the node)
//	routes[].when: <expr>  → Node.Run → branch target
//	while: <expr>          → Node.While      (continue the loop)
//	set:   {k: <expr>}     → Node.Run        (compute node)
//	kind: go / action: x   → Node.Run        (registered Go function)
//
// Nothing here evaluates business logic at compile time; expressions are
// closures over flow.Context so they see the live run state.
func CompilePipeline(p *config.Pipeline) (*flow.Definition, error) {
	if p == nil {
		return nil, core.NewError(core.CodeConfigInvalid, "nil pipeline")
	}
	// Validate first: every error surfaces with the YAML path, before any node
	// is built. Loading a broken pipeline must never produce a half-built flow.
	if err := config.ValidatePipeline(p); err != nil {
		return nil, err
	}

	nodes := make([]*flow.Node, 0, len(p.Nodes))
	for i := range p.Nodes {
		n, err := compileNode(&p.Nodes[i])
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}

	def := &flow.Definition{
		Name:        p.Name,
		Description: p.Description,
		Entry:       p.Entry,
		Nodes:       nodes,
		MaxSteps:    p.MaxSteps,
	}
	if p.Retry != nil {
		def.Retry = retryPolicyFrom(p.Retry)
	}
	// flow.Validate catches graph problems the YAML validator cannot see
	// (it works on ids only; flow works on the built node graph).
	if err := flow.Validate(def); err != nil {
		return nil, err
	}
	return def, nil
}

// CompilePipelines compiles a list, rejecting duplicate names.
func CompilePipelines(ps []config.Pipeline) ([]*flow.Definition, error) {
	seen := map[string]struct{}{}
	out := make([]*flow.Definition, 0, len(ps))
	for i := range ps {
		def, err := CompilePipeline(&ps[i])
		if err != nil {
			return nil, err
		}
		if _, dup := seen[def.Name]; dup {
			return nil, core.NewError(core.CodeConfigInvalid,
				"duplicate pipeline %q", def.Name)
		}
		seen[def.Name] = struct{}{}
		out = append(out, def)
	}
	return out, nil
}

func compileNode(pn *config.PipelineNode) (*flow.Node, error) {
	n := &flow.Node{
		ID:          pn.ID,
		Description: pn.Description,
		Next:        pn.Next,
		OnErrorNext: pn.OnErrorNext,
		// Declarative graphs are data: a node guarded by `when:` may never run,
		// so a reference to its output is legitimately absent. Failing the whole
		// release because an optional branch did not execute would make the
		// declarative layer unusable for real pipelines.
		AllowMissingRefs: true,
	}
	if pn.Timeout.Duration > 0 {
		n.Timeout = int64(pn.Timeout.Duration)
	}
	if pn.Retry != nil {
		n.Retry = retryPolicyFrom(pn.Retry)
	}
	if pn.When != "" {
		src := pn.When
		n.When = func(ctx *flow.Context) bool {
			ok, err := expr.EvalBool(src, exprScope(ctx))
			if err != nil {
				// A broken condition must not silently pass: report it as false
				// and let the node emit a failure via its own Run if it matters.
				// ValidateExpr already rejected syntax errors at load time, so
				// reaching here means a runtime type problem.
				ctx.Emit(core.EventLog, map[string]any{
					"level": "error", "msg": "when-expression failed",
					"node": pn.ID, "expr": src, "error": err.Error(),
				})
				return false
			}
			return ok
		}
	}

	switch pn.Kind {
	case "agent":
		// A node-level `model:` becomes the "agent@model" form, which Loop.Run
		// resolves before starting the run. This keeps flow.CallAgent's signature
		// stable (no ripple through every node implementation) while still
		// letting a node choose its own model.
		agentID := pn.Agent
		if pn.Model != "" {
			agentID = pn.Agent + "@" + pn.Model
		}
		base := flow.AgentNode(pn.ID, agentID, pn.Prompt)
		n.Kind = base.Kind
		n.Run = base.Run
	case "tool":
		base := flow.ToolNode(pn.ID, pn.Tool, pn.Args)
		n.Kind = base.Kind
		n.Run = base.Run
	case "compute":
		n.Kind = flow.KindTransform
		sets := pn.Set
		id := pn.ID
		n.Run = func(ctx *flow.Context) (any, error) {
			out := map[string]any{}
			for k, src := range sets {
				v, err := expr.Eval(src, exprScope(ctx))
				if err != nil {
					return nil, core.NewError(core.CodeFlowNodeFailed,
						"node %q: compute %q failed: %v", id, k, err)
				}
				ctx.State[k] = v
				out[k] = v
			}
			return out, nil
		}
	case "branch":
		n.Kind = flow.KindBranch
		routes := pn.Routes
		elseTo := pn.Else
		id := pn.ID
		// Record the routes for display. The executor resolves the target inside
		// Run, so without this a diagram shows a branch node with no outgoing
		// edges — the one thing the reader wants to see.
		for _, r := range routes {
			label := r.When
			if label == "" {
				label = "else"
			}
			n.Edges = append(n.Edges, flow.NodeEdge{To: r.To, Label: label, Kind: flow.EdgeRoute})
		}
		if elseTo != "" {
			n.Edges = append(n.Edges, flow.NodeEdge{To: elseTo, Label: "else", Kind: flow.EdgeRoute})
		}
		n.Run = func(ctx *flow.Context) (any, error) {
			for i, r := range routes {
				if r.When == "" {
					return r.To, nil
				}
				ok, err := expr.EvalBool(r.When, exprScope(ctx))
				if err != nil {
					return nil, core.NewError(core.CodeFlowNodeFailed,
						"node %q: route %d condition failed: %v", id, i, err)
				}
				if ok {
					return r.To, nil
				}
			}
			return elseTo, nil
		}
	case "loop":
		body, err := compileNode(pn.Body)
		if err != nil {
			return nil, err
		}
		n.Kind = flow.KindLoop
		n.Body = body
		n.MaxIterations = pn.MaxIterations
		if pn.While != "" {
			src := pn.While
			id := pn.ID
			n.While = func(last any, ctx *flow.Context) bool {
				// The loop body's last output is visible as `prev` inside while.
				saved, hadSaved := ctx.State["__prev"]
				ctx.State["__prev"] = last
				defer func() {
					if hadSaved {
						ctx.State["__prev"] = saved
					} else {
						delete(ctx.State, "__prev")
					}
				}()
				ok, err := expr.EvalBool(src, exprScope(ctx))
				if err != nil {
					ctx.Emit(core.EventLog, map[string]any{
						"level": "error", "msg": "while-expression failed",
						"node": id, "expr": src, "error": err.Error(),
					})
					return false
				}
				return ok
			}
		}
	case "map":
		body, err := compileNode(pn.Body)
		if err != nil {
			return nil, err
		}
		n.Kind = flow.KindMap
		n.Body = body
		n.Concurrency = pn.Concurrency
		src := pn.Items
		id := pn.ID
		n.Items = func(ctx *flow.Context) []any {
			v, err := expr.Eval(src, exprScope(ctx))
			if err != nil {
				ctx.Emit(core.EventLog, map[string]any{
					"level": "error", "msg": "items-expression failed",
					"node": id, "expr": src, "error": err.Error(),
				})
				return nil
			}
			list, _ := v.([]any)
			return list
		}
	case "parallel":
		branches := make([]*flow.Node, 0, len(pn.Branches))
		for _, b := range pn.Branches {
			bn, err := compileNode(b)
			if err != nil {
				return nil, err
			}
			branches = append(branches, bn)
		}
		n.Kind = flow.KindParallel
		n.Mode = pn.Mode
		n.Branches = branches
	case "approval":
		base := flow.ApprovalNode(pn.ID, pn.Question, pn.OnDeny)
		n.Kind = base.Kind
		n.Question = base.Question
		n.OnDeny = base.OnDeny
	case "choose":
		// Options is an expression over the live scope so the candidate list can
		// come from an upstream query node (routes, hotels...).
		src := pn.Options
		id := pn.ID
		options := func(ctx *flow.Context) []flow.Choice {
			v, err := expr.Eval(src, exprScope(ctx))
			if err != nil {
				ctx.Emit(core.EventLog, map[string]any{
					"level": "error", "msg": "choose options expression failed",
					"node": id, "expr": src, "error": err.Error(),
				})
				return nil
			}
			return toChoices(v)
		}
		base := flow.ChooseNode(pn.ID, pn.Question, pn.Save, options, pn.Default)
		// Notice must be set on the SAME node the Run closure reads back, so it is
		// assigned on base (the returned node) and then mirrored into n.
		base.Notice = pn.Notice
		n.Kind = base.Kind
		n.Question = base.Question
		n.Save = base.Save
		n.Options = base.Options
		n.Default = base.Default
		n.Notice = base.Notice
		n.Run = base.Run
	case "subflow":
		input := pn.SubInput
		n.Kind = flow.KindSubflow
		n.Flow = pn.Flow
		if len(input) > 0 {
			n.SubInput = func(ctx *flow.Context) map[string]any {
				rendered, _ := flow.RenderValue(input, flow.ScopeOf(ctx))
				if m, ok := rendered.(map[string]any); ok {
					return m
				}
				return nil
			}
		}
	case "go":
		fn, ok := flow.LookupAction(pn.Action)
		if !ok {
			return nil, core.NewError(core.CodeConfigInvalid,
				"node %q: go action %q is not registered (call flow.RegisterAction)",
				pn.ID, pn.Action)
		}
		n.Kind = flow.KindTransform
		n.Run = fn
	default:
		return nil, core.NewError(core.CodeConfigInvalid,
			"node %q: unknown kind %q", pn.ID, pn.Kind)
	}

	return n, nil
}

// exprScope builds the evaluation scope from the live flow context.
//
// It delegates the "what is visible as item/index/prev" decision to
// flow.ScopeOf instead of re-deriving it: templates and expressions must agree
// on that mapping, and a second copy would drift the moment one of them changes
// (for example if `__prev` stopped being set for loop bodies).
func exprScope(ctx *flow.Context) expr.ExprScope {
	ts := flow.ScopeOf(ctx)
	return expr.ExprScope{
		Input:   ts.Input,
		Outputs: ts.Outputs,
		State:   ts.State,
		Extra:   ts.Extra,
	}
}

// retryPolicyFrom converts the YAML config (where Jitter is an optional pointer
// so "unset" is distinguishable from 0) into the runtime policy.
func retryPolicyFrom(r *config.RetryConfig) *core.RetryPolicy {
	if r == nil {
		return nil
	}
	p := &core.RetryPolicy{
		Attempts: r.Attempts,
		Base:     r.Base.Duration,
		Max:      r.Max.Duration,
	}
	if r.Jitter != nil {
		p.Jitter = *r.Jitter
	}
	return p
}

// compileTimeGuard keeps the time import meaningful if RetryConfig ever changes
// shape; it documents that durations are resolved at compile time, not per run.
var _ = time.Second

// toChoices normalises an expression result into a choice list.
//
// Accepts both shapes a query node naturally produces:
//
//	["train", "plane"]                                  → value == label
//	[{value: "G1", label: "G1 高铁 ¥553"}, ...]         → explicit label
//
// Anything else is skipped rather than failing the node: a partially malformed
// list should still let the human choose among the well-formed entries.
func toChoices(v any) []flow.Choice {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]flow.Choice, 0, len(list))
	for _, item := range list {
		switch t := item.(type) {
		case string:
			if t != "" {
				out = append(out, flow.Choice{Value: t, Label: t})
			}
		case map[string]any:
			value, _ := t["value"].(string)
			label, _ := t["label"].(string)
			if value == "" {
				// Allow {mode: "train"} shorthand by falling back to a single
				// key when no explicit value is given.
				if mode, ok := t["mode"].(string); ok {
					value = mode
				}
			}
			if value == "" {
				continue
			}
			if label == "" {
				label = value
			}
			out = append(out, flow.Choice{Value: value, Label: label})
		}
	}
	return out
}
