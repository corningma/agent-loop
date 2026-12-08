package model

import (
	"fmt"
	"sort"
	"sync"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
)

// ProviderFactory builds a provider from its config.
type ProviderFactory func(id string, cfg config.Provider) Provider

// ProviderRegistry holds provider instances keyed by config name.
//
// Custom providers register a factory under a kind name, which is how Go code
// (rather than a plugin file) extends the set of supported upstreams.
type ProviderRegistry struct {
	mu        sync.RWMutex
	factories map[string]ProviderFactory
	instances map[string]Provider
}

// NewProviderRegistry returns a registry with the built-in kinds registered by
// the caller (see runtime.RegisterBuiltinProviders) so this package stays free
// of provider-specific imports.
func NewProviderRegistry() *ProviderRegistry {
	return &ProviderRegistry{
		factories: map[string]ProviderFactory{},
		instances: map[string]Provider{},
	}
}

// Register adds a factory for a kind.
func (r *ProviderRegistry) Register(kind string, f ProviderFactory) *ProviderRegistry {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[kind] = f
	return r
}

// Set installs a ready-made provider (tests, dependency injection).
func (r *ProviderRegistry) Set(id string, p Provider) *ProviderRegistry {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.instances[id] = p
	return r
}

// Init instantiates every configured provider.
func (r *ProviderRegistry) Init(cfg *config.Config) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for id, pc := range cfg.Providers {
		factory, ok := r.factories[string(pc.Kind)]
		if !ok {
			known := make([]string, 0, len(r.factories))
			for k := range r.factories {
				known = append(known, k)
			}
			sort.Strings(known)
			return core.NewError(core.CodeConfigInvalid,
				"unknown provider kind %q for provider %q (registered: %v)", pc.Kind, id, known).
				WithDetails(map[string]any{"provider": id, "kind": string(pc.Kind)})
		}
		r.instances[id] = factory(id, pc)
	}
	return nil
}

// Get returns a provider or a classified error.
func (r *ProviderRegistry) Get(id string) (Provider, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.instances[id]
	if !ok {
		known := make([]string, 0, len(r.instances))
		for k := range r.instances {
			known = append(known, k)
		}
		sort.Strings(known)
		return nil, core.NewError(core.CodeConfigInvalid,
			"provider %q is not initialised (known: %v)", id, known)
	}
	return p, nil
}

// List returns the initialised provider ids.
func (r *ProviderRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.instances))
	for k := range r.instances {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ModelRegistry holds model aliases.
type ModelRegistry struct {
	mu     sync.RWMutex
	models map[string]config.Model
	order  []string
}

// NewModelRegistry indexes the configured models.
func NewModelRegistry(models []config.Model) *ModelRegistry {
	r := &ModelRegistry{models: map[string]config.Model{}}
	for _, m := range models {
		r.Register(m)
	}
	return r
}

// Register adds or replaces a model.
func (r *ModelRegistry) Register(m config.Model) *ModelRegistry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.models[m.ID]; !exists {
		r.order = append(r.order, m.ID)
	}
	r.models[m.ID] = m
	return r
}

// Get returns a model or a classified error.
func (r *ModelRegistry) Get(id string) (config.Model, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.models[id]
	if !ok {
		return config.Model{}, core.NewError(core.CodeConfigInvalid,
			"unknown model %q (known: %v)", id, r.listLocked())
	}
	return m, nil
}

// List returns models in registration order.
func (r *ModelRegistry) List() []config.Model {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]config.Model, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.models[id])
	}
	return out
}

func (r *ModelRegistry) listLocked() []string { return append([]string{}, r.order...) }

// Chain resolves a model plus its ordered fallback chain, deduplicated and
// cycle-safe.
func (r *ModelRegistry) Chain(id string, maxDepth int) []config.Model {
	if maxDepth <= 0 {
		maxDepth = 4
	}
	var out []config.Model
	seen := map[string]struct{}{}

	var visit func(string, int)
	visit = func(current string, depth int) {
		if depth > maxDepth {
			return
		}
		if _, dup := seen[current]; dup {
			return
		}
		m, err := r.Get(current)
		if err != nil {
			return
		}
		seen[current] = struct{}{}
		out = append(out, m)
		for _, f := range m.Fallback {
			visit(f, depth+1)
		}
	}
	visit(id, 0)
	return out
}

var _ = fmt.Sprintf
