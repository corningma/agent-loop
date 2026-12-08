package tool

import (
	"context"
	"reflect"
	"sync"

	"github.com/enterprise/agentloop/core"
)

// SideEffect classifies what a tool does to the outside world.
type SideEffect string

const (
	SideEffectNone        SideEffect = "none"
	SideEffectRead        SideEffect = "read"
	SideEffectWrite       SideEffect = "write"
	SideEffectNetwork     SideEffect = "network"
	SideEffectDestructive SideEffect = "destructive"
)

// Result is what a tool hands back.
type Result struct {
	// Content is fed to the model. Keep it compact and information-dense.
	Content string
	// Data is the structured payload for the application; never sent to the model.
	Data any
	// IsError marks a recoverable, model-visible failure.
	IsError bool
	// StopRun asks the loop to finish after this turn.
	StopRun bool
	// CostUSD lets a tool report its own spend.
	CostUSD float64
}

// ApprovalRequest is passed to ToolContext.RequestApproval.
type ApprovalRequest struct {
	ToolName string
	Args     map[string]any
	Reason   string
}

// Context is everything a tool may touch. Tools are functions of (args, ctx) so
// they stay testable and free of hidden global state.
type Context struct {
	Ctx     context.Context
	RunID   string
	AgentID string
	Turn    int
	Logger  core.Logger
	Events  *core.EventBus
	State   map[string]any
	Config  map[string]any
	Inputs  map[string]any
	// RequestApproval blocks until a human answers. Nil when none is configured.
	RequestApproval func(ApprovalRequest) (bool, error)
}

// StateGet reads the run scratchpad.
func (c *Context) StateGet(key string) (any, bool) {
	v, ok := c.State[key]
	return v, ok
}

// StateSet writes the run scratchpad.
func (c *Context) StateSet(key string, v any) {
	if c.State == nil {
		c.State = map[string]any{}
	}
	c.State[key] = v
}

// Handler executes a tool with typed arguments.
type Handler[T any] func(ctx *Context, args T) (Result, error)

// Definition describes a tool. T is the argument struct.
type Definition[T any] struct {
	Name        string
	Description string
	// Timeout overrides the default per-call timeout.
	Timeout    int64
	SideEffect SideEffect
	Tags       []string
	// TransformArgs can normalise model drift before validation-sensitive work.
	TransformArgs func(ctx *Context, args T) (T, error)
	Execute       Handler[T]
}

// Registered is a tool with its pre-computed schema and a type-erased executor.
type Registered struct {
	Name        string
	Description string
	Timeout     int64
	SideEffect  SideEffect
	Tags        []string
	Source      string
	// Schema is the JSON Schema handed to the model.
	Schema map[string]any
	// Execute decodes raw arguments, validates them and runs the tool.
	Execute func(ctx *Context, raw map[string]any) (Result, error)
}

// Define wraps a typed Definition into a Registered tool.
func Define[T any](def Definition[T]) *Registered {
	argType := reflect.TypeOf((*T)(nil)).Elem()
	schema := SchemaFor(argType)

	return &Registered{
		Name:        def.Name,
		Description: def.Description,
		Timeout:     def.Timeout,
		SideEffect:  def.SideEffect,
		Tags:        def.Tags,
		Source:      "custom",
		Schema:      schema,
		Execute: func(ctx *Context, raw map[string]any) (Result, error) {
			args, err := DecodeArgs[T](raw)
			if err != nil {
				var verr *ValidationError
				if asValidationError(err, &verr) {
					return Result{
						Content: "Invalid arguments for tool \"" + def.Name + "\":\n  - " +
							joinIssues(verr.Issues) + "\nRetry with corrected arguments.",
						IsError: true,
						Data:    map[string]any{"issues": verr.Issues},
					}, nil
				}
				return Result{Content: err.Error(), IsError: true}, nil
			}
			if def.TransformArgs != nil {
				transformed, terr := def.TransformArgs(ctx, args)
				if terr != nil {
					return Result{}, terr
				}
				args = transformed
			}
			return def.Execute(ctx, args)
		},
	}
}

func asValidationError(err error, target **ValidationError) bool {
	if ve, ok := err.(*ValidationError); ok {
		*target = ve
		return true
	}
	return false
}

func joinIssues(issues []string) string {
	out := ""
	for i, s := range issues {
		if i > 0 {
			out += "\n  - "
		}
		out += s
	}
	return out
}

// Registry holds every registered tool.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]*Registered
	order []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{tools: map[string]*Registered{}}
}

// Register adds a tool, rejecting duplicates and invalid names.
func (r *Registry) Register(t *Registered) *Registry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !validName(t.Name) {
		panic(core.NewError(core.CodeConfigInvalid,
			"invalid tool name %q (allowed: [a-zA-Z0-9_-], max 64 chars; dots are rejected by every provider)", t.Name))
	}
	if _, exists := r.tools[t.Name]; exists {
		panic(core.NewError(core.CodeConfigInvalid, "duplicate tool %q", t.Name))
	}
	if t.Description == "" {
		panic(core.NewError(core.CodeConfigInvalid, "tool %q needs a description (the model reads it)", t.Name))
	}
	r.tools[t.Name] = t
	r.order = append(r.order, t.Name)
	return r
}

// RegisterAll adds several tools.
func (r *Registry) RegisterAll(tools ...*Registered) *Registry {
	for _, t := range tools {
		r.Register(t)
	}
	return r
}

// TryRegister returns an error instead of panicking; useful for plugin loading.
func (r *Registry) TryRegister(t *Registered) error {
	if t == nil {
		return core.NewError(core.CodeConfigInvalid, "nil tool")
	}
	if !validName(t.Name) {
		return core.NewError(core.CodeConfigInvalid, "invalid tool name %q", t.Name)
	}
	if t.Description == "" {
		return core.NewError(core.CodeConfigInvalid, "tool %q needs a description (the model reads it)", t.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[t.Name]; exists {
		return core.NewError(core.CodeConfigInvalid, "duplicate tool %q", t.Name)
	}
	r.tools[t.Name] = t
	r.order = append(r.order, t.Name)
	return nil
}

// Get returns a tool or a classified error.
func (r *Registry) Get(name string) (*Registered, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	if !ok {
		return nil, core.NewError(core.CodeToolNotFound,
			"unknown tool %q (registered: %v)", name, r.order)
	}
	return t, nil
}

// Has reports whether a tool is registered.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tools[name]
	return ok
}

// Names returns registered tool names in order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string{}, r.order...)
}

// All returns every tool.
func (r *Registry) All() []*Registered {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Registered, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.tools[name])
	}
	return out
}

// Unregister removes a tool (tests, dynamic feature flags).
func (r *Registry) Unregister(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tools[name]; !ok {
		return false
	}
	delete(r.tools, name)
	for i, n := range r.order {
		if n == name {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	return true
}

func validName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
