package flow

import (
	"fmt"
	"strings"
	"sync"

	"github.com/enterprise/agentloop/core"
)

// Registry holds flow definitions.
type Registry struct {
	mu    sync.RWMutex
	flows map[string]*Definition
	order []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{flows: map[string]*Definition{}}
}

// Register validates and adds a flow.
func (r *Registry) Register(def *Definition) error {
	if def == nil {
		return core.NewError(core.CodeFlowInvalid, "nil flow definition")
	}
	if err := Validate(def); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.flows[def.Name]; exists {
		return core.NewError(core.CodeFlowInvalid, "duplicate flow %q", def.Name)
	}
	r.flows[def.Name] = def
	r.order = append(r.order, def.Name)
	return nil
}

// Get returns a flow by name.
func (r *Registry) Get(name string) (*Definition, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.flows[name]
	if !ok {
		return nil, core.NewError(core.CodeFlowInvalid,
			"unknown flow %q (registered: %v)", name, r.order)
	}
	return def, nil
}

// Has reports whether a flow exists.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.flows[name]
	return ok
}

// List returns registered flows in order.
func (r *Registry) List() []*Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Definition, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.flows[name])
	}
	return out
}

// Names returns flow names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string{}, r.order...)
}

// Validate checks structural integrity so a broken graph fails at registration
// rather than mid-run.
func Validate(def *Definition) error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if def.Name == "" {
		add("flow is missing a name")
	}
	if len(def.Nodes) == 0 {
		add("flow %q has no nodes", def.Name)
	}

	ids := map[string]struct{}{}
	for _, n := range def.Nodes {
		if n.ID == "" {
			add("flow %q has a node without an id", def.Name)
			continue
		}
		if _, dup := ids[n.ID]; dup {
			add("duplicate node id %q", n.ID)
		}
		ids[n.ID] = struct{}{}
	}
	if def.Entry != "" {
		if _, ok := ids[def.Entry]; !ok {
			add("entry node %q does not exist", def.Entry)
		}
	}

	checkRef := func(nodeID, target, where string) {
		if target == "" {
			return
		}
		if _, ok := ids[target]; !ok {
			add("%s points to unknown node %q", where, target)
		}
	}

	for _, n := range def.Nodes {
		checkRef(n.ID, n.Next, fmt.Sprintf("node %q.next", n.ID))
		checkRef(n.ID, n.OnErrorNext, fmt.Sprintf("node %q.onErrorNext", n.ID))
		checkRef(n.ID, n.OnDeny, fmt.Sprintf("node %q.onDeny", n.ID))

		switch n.Kind {
		case KindBranch:
			if n.Next != "" {
				add("branch node %q must use routes/else, not next", n.ID)
			}
		case KindParallel:
			if len(n.Branches) == 0 {
				add("parallel node %q has no branches", n.ID)
			}
			for _, b := range n.Branches {
				if b.Kind == KindBranch || b.Kind == KindParallel {
					add("parallel node %q cannot nest %s nodes (use a subflow)", n.ID, b.Kind)
				}
				if b.ID == "" {
					add("parallel node %q has a branch without an id", n.ID)
				}
			}
			if n.Mode != "" && n.Mode != "all" && n.Mode != "any" {
				add("parallel node %q has invalid mode %q (want all|any)", n.ID, n.Mode)
			}
		case KindMap:
			if n.Body == nil {
				add("map node %q has no body", n.ID)
			} else if n.Body.Kind == KindBranch {
				add("map node %q body cannot be a branch", n.ID)
			}
		case KindLoop:
			if n.Body == nil {
				add("loop node %q has no body", n.ID)
			}
			if n.MaxIterations <= 0 {
				add("loop node %q needs maxIterations", n.ID)
			}
		case KindApproval:
			if n.Question == "" {
				add("human-approval node %q needs a question", n.ID)
			}
		case KindChoose:
			if n.Question == "" {
				add("choose node %q needs a question", n.ID)
			}
			if n.Run == nil {
				add("choose node %q needs a Run function (use ChooseNode)", n.ID)
			}
		case KindSubflow:
			if n.Flow == "" {
				add("subflow node %q needs a flow name", n.ID)
			}
		case KindAgent:
			if n.Run == nil {
				add("agent node %q needs a Run function", n.ID)
			}
		case KindTool:
			if n.Run == nil {
				add("tool node %q needs a Run function", n.ID)
			}
		case KindTransform:
			if n.Run == nil {
				add("transform node %q needs a Run function", n.ID)
			}
		}
	}

	if len(problems) > 0 {
		return core.NewError(core.CodeFlowInvalid,
			"invalid flow %q:\n  - %s", def.Name, strings.Join(problems, "\n  - ")).
			WithDetails(map[string]any{"flow": def.Name, "problems": problems})
	}
	return nil
}
