// Package flow implements declarative multi-step orchestration: a graph of
// nodes that may call agents, tools, deterministic transforms, branches,
// concurrent groups, loops and human approval gates.
package flow

import (
	"context"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/runner"
)

// Kind identifies a node type.
type Kind string

const (
	KindAgent     Kind = "agent"
	KindTool      Kind = "tool"
	KindTransform Kind = "transform"
	KindBranch    Kind = "branch"
	KindParallel  Kind = "parallel"
	KindApproval  Kind = "human-approval"
	KindMap       Kind = "map"
	KindLoop      Kind = "loop"
	KindSubflow   Kind = "subflow"
	KindChoose    Kind = "choose"
)

// Choice is one selectable option presented to a human.
//
// Value is what the flow stores; Label is what the human reads. Keeping them
// separate means an option list can be localized or elaborated without the
// pipeline depending on the display text (a machine id like "G1234" stays
// stable while the label may gain "(¥553, 08:00-12:00)").
type Choice struct {
	Value string
	Label string
}

// Context is what every node receives.
//
// State is shared and mutable; Outputs holds the value of each completed node so
// later nodes can reference them by id.
type Context struct {
	Ctx     context.Context
	RunID   string
	Input   map[string]any
	Outputs map[string]any
	State   map[string]any
	Logger  core.Logger
	Events  *core.EventBus
	Config  map[string]any
	// CallAgent runs an agent by id and returns its result.
	CallAgent func(ctx context.Context, agentID, message string, inputs map[string]any) (*runner.Result, error)
	// CallTool runs a registered tool directly, without an LLM round trip.
	CallTool func(ctx context.Context, name string, args map[string]any) (any, string, error)
	// Approve asks a human; nil means no approver is configured.
	Approve func(ctx context.Context, question string) (bool, error)
	// Choose asks a human to pick one of several options and returns the picked
	// value. Distinct from Approve on purpose: an approval answers "may I?", a
	// choice answers "which one?", and collapsing them would force callers of a
	// multi-option gate to invent a yes/no question that loses the payload.
	Choose func(ctx context.Context, question string, options []Choice) (string, error)
	// Items/Index are set inside map and loop bodies.
	Items any
	Index int
	// AllowMissingRefs mirrors Node.AllowMissingRefs for the node being run.
	// Set by the executor, read by the node bodies.
	AllowMissingRefs bool
}

// Emit publishes a flow-scoped event.
func (c *Context) Emit(eventType core.EventType, data map[string]any) {
	if c.Events == nil {
		return
	}
	payload := map[string]any{}
	for k, v := range data {
		payload[k] = v
	}
	c.Events.Emit(eventType, -1, payload)
}

// Previous returns the output of the node that led here.
func (c *Context) Previous() (any, bool) {
	v, ok := c.State["__prev"]
	return v, ok
}

// Node is one step. Implementations return their output, which is stored under
// the node's id, and optionally the id of the next node to run.
type Node struct {
	ID          string
	Kind        Kind
	Description string
	// Timeout bounds a single attempt; zero uses the flow default.
	Timeout int64
	// Retry overrides the flow-level retry policy for this node.
	Retry *core.RetryPolicy
	// When skips the node when it returns false.
	When func(ctx *Context) bool
	// Next is a static successor. Empty means "the flow ends here" unless the
	// node itself returns a target.
	Next string
	// NextFunc computes the successor from the node output.
	NextFunc func(output any, ctx *Context) string
	// OnErrorNext routes here instead of failing the flow when the node errors.
	OnErrorNext string
	// Run executes the node.
	Run func(ctx *Context) (any, error)
	// Branches holds the concurrent children of a parallel node.
	Branches []*Node
	// Mode is "all" (default) or "any" for parallel nodes.
	Mode string
	// Body is the child node of map/loop nodes.
	Body *Node
	// MaxIterations bounds loop nodes.
	MaxIterations int
	// While continues a loop while it returns true.
	While func(last any, ctx *Context) bool
	// Items produces the slice a map node iterates.
	Items func(ctx *Context) []any
	// Concurrency bounds a map node's parallelism.
	Concurrency int
	// Flow names the target of a subflow node.
	Flow string
	// SubInput builds the subflow input.
	SubInput func(ctx *Context) map[string]any
	// Question is the prompt of a human-approval node.
	Question string
	// OnDeny routes a denied approval; empty stops the flow.
	OnDeny string
	// Options is the candidate list of a choose node. It is resolved at run time
	// so it can depend on an upstream node's output (the routes we just queried).
	Options func(ctx *Context) []Choice
	// Save is the state key a choose node writes the picked value to, so later
	// nodes read it as ${state.<save>} instead of threading it through outputs.
	Save string
	// Default is applied when the chooser cannot decide (no chooser wired, empty
	// answer). Empty means "fail rather than guess".
	Default string
	// Notice is an optional advisory shown separately from the question, e.g.
	// "已退票，请重新选择". Kept out of Question on purpose: a UI needs to style
	// it differently, and burying it in the question text made a repeat prompt
	// look identical to the first one.
	Notice string
	// Edges describes the outgoing transitions this node can take, for display.
	//
	// Next/OnErrorNext/OnDeny only cover unconditional jumps. A branch computes
	// its target inside Run, so a viewer given only Next would draw no branch
	// edges at all — hiding exactly the routing the diagram exists to show.
	// Empty for Go-authored flows; declarative compilation fills it in.
	//
	// Display only: nothing in the executor reads it, so an inaccurate value
	// misdraws a diagram but cannot change what a run does.
	Edges []NodeEdge
	// AllowMissingRefs downgrades unresolved template references from a node
	// failure to empty strings.
	//
	// Default false, because a Go-authored flow benefits from loud prompt drift:
	// rewriting a prompt that silently lost a variable is worse than failing.
	//
	// Declarative pipelines set it true: their graph is data, and a node guarded
	// by `when:` may never run, so references to its output are legitimately
	// absent. There, an unresolved reference is a value, not a bug.
	AllowMissingRefs bool
}

// NodeEdge is one labelled outgoing transition, used only to draw a flow.
type NodeEdge struct {
	// To is the successor node id.
	To string
	// Label describes when this edge is taken (a route condition, "else",
	// "error", "deny"). Empty for the unconditional Next.
	Label string
	// Kind separates ordinary transitions from the error/deny/loop variants so
	// a diagram can style them differently.
	Kind EdgeKind
}

// EdgeKind classifies a NodeEdge for rendering.
type EdgeKind string

const (
	EdgeNext  EdgeKind = "next"
	EdgeRoute EdgeKind = "route"
	EdgeError EdgeKind = "error"
	EdgeDeny  EdgeKind = "deny"
	EdgeLoop  EdgeKind = "loop"
)

// Definition is a whole flow.
type Definition struct {
	Name        string
	Description string
	Version     int
	Entry       string
	Nodes       []*Node
	// Retry is the default retry policy for nodes that do not override it.
	Retry *core.RetryPolicy
	// MaxSteps bounds node transitions (cycle guard).
	MaxSteps int
}

// TraceEntry records one node execution.
type TraceEntry struct {
	NodeID     string `json:"nodeId"`
	Kind       Kind   `json:"kind"`
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs"`
	Visits     int    `json:"visits"`
}

// Trace statuses.
const (
	TraceOK      = "ok"
	TraceSkipped = "skipped"
	TraceError   = "error"
)

// RunResult is the outcome of a flow run.
type RunResult struct {
	RunID      string         `json:"runId"`
	Flow       string         `json:"flow"`
	Status     string         `json:"status"`
	Outputs    map[string]any `json:"outputs"`
	Trace      []TraceEntry   `json:"trace"`
	Result     any            `json:"result,omitempty"`
	DurationMs int64          `json:"durationMs"`
	Error      *RunError      `json:"error,omitempty"`
}

// RunError is the serialised flow failure.
type RunError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Flat is a convenience view of the last successful node's output.
func (r *RunResult) LastOutput() (any, bool) {
	for i := len(r.Trace) - 1; i >= 0; i-- {
		if r.Trace[i].Status == TraceOK {
			v, ok := r.Outputs[r.Trace[i].NodeID]
			return v, ok
		}
	}
	return nil, false
}

var _ = model.Message{}
