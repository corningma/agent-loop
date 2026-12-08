package model

import (
	"context"
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
)

// RouteHooks observes router decisions.
type RouteHooks struct {
	OnRequest  func(modelID, providerID string, attempt, messages int)
	OnResponse func(resp *Response, modelID string, costUSD float64)
	OnRetry    func(modelID string, attempt int, delay time.Duration, err error)
	OnFallback func(from, to string, err error)
}

// RouteOptions controls one routed call.
type RouteOptions struct {
	Retry         core.RetryPolicy
	Ctx           context.Context
	AllowFallback bool
	Hooks         RouteHooks
}

// RouteResult carries the response plus the accounting the caller needs.
type RouteResult struct {
	Response *Response
	ModelID  string
	CostUSD  float64
	Attempts int
}

// Router sends requests to providers, retrying transient failures and walking
// the model's fallback chain on hard failures.
//
// All provider traffic goes through here so usage and cost accounting happen in
// exactly one place.
type Router struct {
	models    *ModelRegistry
	providers *ProviderRegistry
}

// NewRouter wires the two registries.
func NewRouter(models *ModelRegistry, providers *ProviderRegistry) *Router {
	return &Router{models: models, providers: providers}
}

// Models exposes the model registry (read-mostly).
func (r *Router) Models() *ModelRegistry { return r.models }

// Providers exposes the provider registry.
func (r *Router) Providers() *ProviderRegistry { return r.providers }

// Complete performs one logical model call.
func (r *Router) Complete(req Request, opts RouteOptions) (*RouteResult, error) {
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	chain := []config.Model{req.Model}
	if opts.AllowFallback {
		chain = r.models.Chain(req.Model.ID, 4)
	}
	if len(chain) == 0 {
		return nil, core.NewError(core.CodeConfigInvalid, "model %q has no resolvable chain", req.Model.ID)
	}

	var lastErr error

	for i, m := range chain {
		provider, err := r.providers.Get(m.Provider)
		if err != nil {
			lastErr = err
			continue
		}

		attempt := 0
		var resp *Response
		err = core.WithRetry(ctx, opts.Retry, func(n int) error {
			attempt = n
			if opts.Hooks.OnRequest != nil {
				opts.Hooks.OnRequest(m.ID, provider.ID(), n, len(req.Messages))
			}
			modelReq := req
			modelReq.Model = m
			out, callErr := provider.Complete(ProviderContext{Ctx: ctx, RequestID: core.NewID("req")}, modelReq)
			if callErr != nil {
				return callErr
			}
			resp = out
			return nil
		}, core.RetryHooks{OnRetry: func(n int, err error, delay time.Duration) {
			if opts.Hooks.OnRetry != nil {
				opts.Hooks.OnRetry(m.ID, n, delay, err)
			}
		}})

		if err == nil && resp != nil {
			cost := CostUSD(m, resp.Usage)
			if opts.Hooks.OnResponse != nil {
				opts.Hooks.OnResponse(resp, m.ID, cost)
			}
			return &RouteResult{Response: resp, ModelID: m.ID, CostUSD: cost, Attempts: attempt}, nil
		}

		lastErr = err
		next := i + 1
		if next >= len(chain) {
			break
		}
		if opts.Hooks.OnFallback != nil {
			opts.Hooks.OnFallback(m.ID, chain[next].ID, err)
		}
	}

	if lastErr == nil {
		lastErr = core.NewError(core.CodeProviderError, "all models failed for %q", req.Model.ID)
	}
	return nil, core.From(lastErr, core.CodeProviderError,
		"all models failed for %q", req.Model.ID)
}

// Stream performs a streaming call. Fallback only happens before the first
// delta: once bytes have been emitted switching models would corrupt output.
func (r *Router) Stream(req Request, opts RouteOptions, onDelta func(StreamDelta) error) (*RouteResult, error) {
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	chain := []config.Model{req.Model}
	if opts.AllowFallback {
		chain = r.models.Chain(req.Model.ID, 4)
	}

	var lastErr error
	for i, m := range chain {
		provider, err := r.providers.Get(m.Provider)
		if err != nil {
			lastErr = err
			continue
		}
		streamer, ok := provider.(Streamer)
		if !ok {
			modelReq := req
			modelReq.Model = m
			resp, callErr := provider.Complete(ProviderContext{Ctx: ctx, RequestID: core.NewID("req")}, modelReq)
			if callErr != nil {
				lastErr = callErr
			} else {
				if resp.Content != "" && onDelta != nil {
					if derr := onDelta(StreamDelta{Type: "text", Text: resp.Content}); derr != nil {
						return nil, derr
					}
				}
				cost := CostUSD(m, resp.Usage)
				return &RouteResult{Response: resp, ModelID: m.ID, CostUSD: cost, Attempts: 1}, nil
			}
		} else {
			modelReq := req
			modelReq.Model = m
			deltas, errs := streamer.Stream(ProviderContext{Ctx: ctx, RequestID: core.NewID("req")}, modelReq)
			var final *Response
			started := false
			for d := range deltas {
				if d.Type == "done" && d.Response != nil {
					final = d.Response
					continue
				}
				if d.Type == "text" && d.Text != "" {
					started = true
				}
				if onDelta != nil {
					if derr := onDelta(d); derr != nil {
						return nil, derr
					}
				}
			}
			var streamErr error
			for e := range errs {
				if e != nil {
					streamErr = e
				}
			}
			if streamErr == nil && final != nil {
				cost := CostUSD(m, final.Usage)
				return &RouteResult{Response: final, ModelID: m.ID, CostUSD: cost, Attempts: 1}, nil
			}
			lastErr = streamErr
			if started {
				// Bytes already reached the caller: do not silently switch models.
				return nil, core.From(streamErr, core.CodeProviderError, "stream failed mid-response for %q", m.ID)
			}
		}

		next := i + 1
		if next >= len(chain) {
			break
		}
		if opts.Hooks.OnFallback != nil {
			opts.Hooks.OnFallback(m.ID, chain[next].ID, lastErr)
		}
	}
	if lastErr == nil {
		lastErr = core.NewError(core.CodeProviderError, "all models failed for %q", req.Model.ID)
	}
	return nil, core.From(lastErr, core.CodeProviderError, "all models failed for %q", req.Model.ID)
}
