// Package server exposes the loop over HTTP with SSE streaming. It depends only
// on the standard library.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/runtime"
)

// Server is the HTTP front end.
type Server struct {
	loop   *runtime.Loop
	cfg    config.Server
	logger core.Logger
	// uiDir, when set, is served at "/" so a bundled viewer can call the API from
	// the same origin. Empty (the default) serves no static files: a server that
	// exposes a directory by default is an information-disclosure bug waiting to
	// happen.
	uiDir string
	mu    sync.Mutex
	runs  map[string]*runTrace
	order []string
	// pending maps a run id to the choose-node coordination object, so a
	// browser can answer a blocked choose node over HTTP. Cleared when the run
	// ends; a missing entry means "nothing is waiting".
	pending map[string]*pendingChoices
}

type runTrace struct {
	mu     sync.Mutex
	events []core.Event
	subs   map[*sseSub]struct{}
	done   bool
}

type sseSub struct {
	ch chan core.Event
}

// New builds the server.
func New(loop *runtime.Loop, cfg config.Server, logger core.Logger) *Server {
	if logger == nil {
		logger = core.NopLogger{}
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	return &Server{
		loop:    loop,
		cfg:     cfg,
		logger:  logger,
		runs:    map[string]*runTrace{},
		pending: map[string]*pendingChoices{},
	}
}

// ServeUI makes the server serve static files from dir at "/".
//
// Must be called before Handler. Kept separate from New so embedding a viewer is
// an explicit decision at the call site.
func (s *Server) ServeUI(dir string) *Server {
	s.uiDir = dir
	return s
}

// Handler returns the root mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	if s.uiDir != "" {
		// Served at the root so the page and the API share an origin (no CORS
		// dance for a local viewer).
		mux.Handle("/", http.FileServer(http.Dir(s.uiDir)))
	}

	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/v1/agents", s.auth(s.handleAgents))
	mux.HandleFunc("/v1/flows", s.auth(s.handleFlows))
	mux.HandleFunc("/v1/tools", s.auth(s.handleTools))
	mux.HandleFunc("/v1/runs", s.auth(s.handleRuns))
	mux.HandleFunc("/v1/runs/", s.auth(s.handleRunSubroutes))
	mux.HandleFunc("/v1/flows/", s.auth(s.handleFlowSubroutes))
	return mux
}

// auth enforces the bearer token when configured.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIKey != "" {
			if r.Header.Get("authorization") != "Bearer "+s.cfg.APIKey {
				writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid or missing bearer token")
				return
			}
		}
		if s.cfg.CORS {
			w.Header().Set("access-control-allow-origin", "*")
			w.Header().Set("access-control-allow-headers", "content-type, authorization")
			w.Header().Set("access-control-allow-methods", "GET, POST, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok", "version": config.Version, "uptimeSec": int(time.Since(startTime).Seconds()),
	})
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	out := make([]map[string]any, 0, len(s.loop.Config.Agents))
	for _, a := range s.loop.Config.Agents {
		out = append(out, map[string]any{
			"id": a.ID, "description": a.Description, "model": a.Model,
			"tools": a.Tools, "tags": a.Tags,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": out})
}

func (s *Server) handleFlows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	out := make([]map[string]any, 0)
	for _, f := range s.loop.Flows.List() {
		nodes := make([]map[string]any, 0, len(f.Nodes))
		for _, n := range f.Nodes {
			// Edges are part of the flow's shape, not an implementation detail: a
			// viewer that cannot draw them can only show a flat node list, which
			// hides the loops and branches that make a pipeline worth reviewing.
			item := map[string]any{
				"id":          n.ID,
				"kind":        string(n.Kind),
				"description": n.Description,
				"next":        n.Next,
			}
			if n.OnErrorNext != "" {
				item["onErrorNext"] = n.OnErrorNext
			}
			if n.OnDeny != "" {
				item["onDeny"] = n.OnDeny
			}
			if n.MaxIterations > 0 {
				item["maxIterations"] = n.MaxIterations
			}
			if len(n.Branches) > 0 {
				ids := make([]string, 0, len(n.Branches))
				for _, b := range n.Branches {
					ids = append(ids, b.ID)
				}
				item["branches"] = ids
			}
			if n.Body != nil {
				item["body"] = n.Body.ID
			}
			// Static route labels. A branch resolves its target inside Run, so
			// without these the viewer would draw a branch with no way out.
			if len(n.Edges) > 0 {
				edges := make([]map[string]any, 0, len(n.Edges))
				for _, e := range n.Edges {
					edges = append(edges, map[string]any{
						"to": e.To, "label": e.Label, "kind": string(e.Kind),
					})
				}
				item["edges"] = edges
			}
			nodes = append(nodes, item)
		}
		out = append(out, map[string]any{
			"name": f.Name, "description": f.Description, "entry": f.Entry, "nodes": nodes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"flows": out})
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	out := make([]map[string]any, 0)
	for _, t := range s.loop.Tools.All() {
		out = append(out, map[string]any{
			"name": t.Name, "description": t.Description,
			"sideEffect": string(t.SideEffect), "source": t.Source,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": out})
}

type runRequest struct {
	Agent   string         `json:"agent"`
	Message string         `json:"message"`
	Inputs  map[string]any `json:"inputs"`
	Meta    map[string]any `json:"meta"`
	Stream  bool           `json:"stream"`
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}

	var req runRequest
	if err := decodeBody(r, s.cfg.MaxBodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", err.Error())
		return
	}
	if req.Agent == "" || req.Message == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "`agent` and `message` are required")
		return
	}

	runID := core.NewID("run")
	trace := s.track(runID)

	ctx, cancel := contextFromRequest(r)
	defer cancel()

	onEvent := func(ev core.Event) { trace.push(ev) }

	if req.Stream || strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		s.streamRun(w, r, ctx, runID, req, trace)
		return
	}

	result, err := s.loop.Run(ctx, req.Agent, runner.Input{
		Message: req.Message, Inputs: req.Inputs, Meta: req.Meta,
	}, runtime.RunOptions{RunID: runID, OnEvent: onEvent})
	trace.finish()

	if err != nil {
		writeError(w, statusFor(err), string(core.CodeOf(err)), err.Error())
		return
	}
	status := http.StatusOK
	if result.Status != runner.StatusCompleted {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, result)
}

// streamRun writes SSE frames straight from the event callback.
//
// Delivery is synchronous on purpose: the event bus invokes listeners inline, so
// writing here guarantees frame order and that nothing is dropped or reordered by
// a competing goroutine. A dead client surfaces as a write error, which cancels
// the run through the request context.
func (s *Server) streamRun(w http.ResponseWriter, r *http.Request, ctx context.Context, runID string, req runRequest, trace *runTrace) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "streaming unsupported by this server")
		return
	}
	openSSE(w)
	flusher.Flush()

	onEvent := func(ev core.Event) {
		trace.push(ev)
		writeSSE(w, string(ev.Type), ev)
		flusher.Flush()
	}

	result, err := s.loop.Run(ctx, req.Agent, runner.Input{
		Message: req.Message, Inputs: req.Inputs, Meta: req.Meta,
	}, runtime.RunOptions{RunID: runID, OnEvent: onEvent})

	if err != nil {
		writeSSE(w, "error", payloadOf(err))
		flusher.Flush()
		trace.finish()
		return
	}
	writeSSE(w, "result", result)
	flusher.Flush()
	trace.finish()
}

// handleRunSubroutes serves GET /v1/runs/:id, POST /v1/runs/:id/resume and
// GET /v1/runs/:id/events.
func (s *Server) handleRunSubroutes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "missing run id")
		return
	}
	runID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "" && r.Method == http.MethodGet:
		snap, err := s.loop.Snapshot(runID)
		if err != nil {
			writeError(w, statusFor(err), string(core.CodeOf(err)), err.Error())
			return
		}
		if snap == nil {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "run not found")
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case action == "resume" && r.Method == http.MethodPost:
		var req struct {
			Message string         `json:"message"`
			Inputs  map[string]any `json:"inputs"`
		}
		if err := decodeBody(r, s.cfg.MaxBodyBytes, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", err.Error())
			return
		}
		ctx, cancel := contextFromRequest(r)
		defer cancel()
		result, err := s.loop.Resume(ctx, runID, runner.Input{Message: req.Message, Inputs: req.Inputs}, runtime.RunOptions{RunID: runID})
		if err != nil {
			writeError(w, statusFor(err), string(core.CodeOf(err)), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)

	case action == "events" && r.Method == http.MethodGet:
		trace, ok := s.lookup(runID)
		if !ok {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "run not tracked in this process")
			return
		}
		openSSE(w)
		flusher, _ := w.(http.Flusher)
		for _, ev := range trace.snapshotEvents() {
			writeSSE(w, string(ev.Type), ev)
		}
		if flusher != nil {
			flusher.Flush()
		}
		if trace.isDone() {
			return
		}
		ch := trace.subscribe()
		defer trace.unsubscribeSink(ch)
		ctx := r.Context()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, open := <-ch:
				if !open {
					return
				}
				writeSSE(w, string(ev.Type), ev)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}

	default:
		writeError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("no route for %s %s", r.Method, r.URL.Path))
	}
}

func (s *Server) handleFlowSubroutes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/flows/")
	parts := strings.Split(strings.Trim(path, "/"), "/")

	// POST /v1/flows/{name}/answer {runId, value}
	// Delivers a choose-node answer to a run that is blocked waiting for it.
	// Kept under /v1/flows/ so a viewer uses one base path for everything.
	if len(parts) == 2 && parts[1] == "answer" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
			return
		}
		s.handleAnswer(w, r)
		return
	}

	if len(parts) < 2 || parts[1] != "run" || r.Method != http.MethodPost {
		writeError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("no route for %s %s", r.Method, r.URL.Path))
		return
	}
	flowName := parts[0]

	var req struct {
		Input  map[string]any `json:"input"`
		OnDeny string         `json:"-"`
	}
	if err := decodeBody(r, s.cfg.MaxBodyBytes, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", err.Error())
		return
	}
	if req.Input == nil {
		req.Input = map[string]any{}
	}

	ctx, cancel := contextFromRequest(r)
	defer cancel()

	// A choose node needs a human channel. Two paths, same validation:
	//   - input.__choices: a pre-queued answer list (scripted runs, CLI parity)
	//   - the interactive channel: the SSE stream announces choice.requested and
	//     the browser POSTs an answer while the flow waits.
	// The interactive channel only exists for streamed runs, because a plain
	// request has no way to deliver an answer mid-flight.
	streaming := strings.Contains(r.Header.Get("Accept"), "text/event-stream")

	runID := core.NewID("flowrun")
	var pending *pendingChoices
	if streaming {
		pending = s.registerPending(runID)
		defer s.clearPending(runID)
	}

	chooser := chooserFromInput(req.Input, pending)

	// Streaming is what lets a viewer highlight nodes as they run instead of
	// staring at a blank pane until the whole flow finishes.
	if streaming {
		s.streamFlow(w, r, flowName, req.Input, runID, chooser)
		return
	}

	result, err := s.loop.RunFlow(ctx, flowName, req.Input, runtime.FlowOptions{
		RunID:   runID,
		Chooser: chooser,
	})
	if err != nil {
		writeError(w, statusFor(err), string(core.CodeOf(err)), err.Error())
		return
	}
	status := http.StatusOK
	if result.Status != "completed" {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, result)
}

// --- run tracking (SSE replay) --------------------------------------------

const maxTrackedRuns = 200

func (s *Server) track(runID string) *runTrace {
	t := &runTrace{subs: map[*sseSub]struct{}{}}
	s.mu.Lock()
	s.runs[runID] = t
	s.order = append(s.order, runID)
	if len(s.order) > maxTrackedRuns {
		for len(s.order) > maxTrackedRuns {
			oldest := s.order[0]
			s.order = s.order[1:]
			if old, ok := s.runs[oldest]; ok && old.isDone() {
				delete(s.runs, oldest)
			}
		}
	}
	s.mu.Unlock()
	return t
}

func (s *Server) lookup(runID string) (*runTrace, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.runs[runID]
	return t, ok
}

func (t *runTrace) push(ev core.Event) {
	t.mu.Lock()
	t.events = append(t.events, ev)
	subs := make([]*sseSub, 0, len(t.subs))
	for sub := range t.subs {
		subs = append(subs, sub)
	}
	t.mu.Unlock()
	for _, sub := range subs {
		select {
		case sub.ch <- ev:
		default: // slow client: drop rather than block the run
		}
	}
}

func (t *runTrace) finish() {
	t.mu.Lock()
	t.done = true
	subs := make([]*sseSub, 0, len(t.subs))
	for sub := range t.subs {
		subs = append(subs, sub)
	}
	t.subs = map[*sseSub]struct{}{}
	t.mu.Unlock()
	for _, sub := range subs {
		close(sub.ch)
	}
}

func (t *runTrace) isDone() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.done
}

func (t *runTrace) snapshotEvents() []core.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]core.Event{}, t.events...)
}

func (t *runTrace) subscribe() <-chan core.Event {
	sub := &sseSub{ch: make(chan core.Event, 64)}
	t.mu.Lock()
	t.subs[sub] = struct{}{}
	t.mu.Unlock()
	return sub.ch
}

func (t *runTrace) unsubscribeSink(ch <-chan core.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for sub := range t.subs {
		if sub.ch == ch {
			delete(t.subs, sub)
			return
		}
	}
}

// --- helpers ---------------------------------------------------------------

func openSSE(w http.ResponseWriter) {
	w.Header().Set("content-type", "text/event-stream; charset=utf-8")
	w.Header().Set("cache-control", "no-cache, no-transform")
	w.Header().Set("connection", "keep-alive")
	w.Header().Set("x-accel-buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
}

func writeSSE(w io.Writer, event string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		http.Error(w, `{"error":{"code":"INTERNAL","message":"encode failure"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("content-length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func decodeBody(r *http.Request, maxBytes int64, target any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func statusFor(err error) int {
	switch core.CodeOf(err) {
	case core.CodeConfigInvalid, core.CodeValidationFailed:
		return http.StatusBadRequest
	case core.CodeGuardrailBlocked:
		return http.StatusUnprocessableEntity
	case core.CodeBudgetExceeded:
		return http.StatusTooManyRequests
	case core.CodeToolNotFound:
		return http.StatusNotFound
	case core.CodeAborted:
		return 499
	default:
		return http.StatusInternalServerError
	}
}

func payloadOf(err error) map[string]any {
	return map[string]any{"code": string(core.CodeOf(err)), "message": err.Error()}
}

var startTime = time.Now()

// FlowNodeSummary is used by tests and the CLI to describe a flow.
type FlowNodeSummary struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// DescribeFlow projects a definition into a serialisable summary.
func DescribeFlow(def *flow.Definition) map[string]any {
	nodes := make([]FlowNodeSummary, 0, len(def.Nodes))
	for _, n := range def.Nodes {
		nodes = append(nodes, FlowNodeSummary{ID: n.ID, Kind: string(n.Kind)})
	}
	return map[string]any{"name": def.Name, "entry": def.Entry, "nodes": nodes}
}

// chooserFromInput builds a chooser that answers choose nodes from the queue in
// input.__choices.
//
// Contract:
//   - "__choices": ["train", "hotel-a"] answers the 1st and 2nd choose node.
//   - an entry starting with "!" means "fail with this message", so a test can
//     assert the failure path through the same interface.
//   - when the queue runs dry the first option is taken, matching the CLI demo;
//     an operator watching the log sees which answer was auto-picked.
func chooserFromInput(input map[string]any, pending *pendingChoices) func(context.Context, string, []flow.Choice) (string, error) {
	raw, hasQueue := input["__choices"]
	if !hasQueue {
		// No pre-queued answers: with a streaming request the viewer answers
		// interactively instead of the flow failing or guessing.
		if pending != nil {
			return pending.await
		}
		return nil
	}

	var queue []string
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if sv, ok := item.(string); ok && strings.TrimSpace(sv) != "" {
				queue = append(queue, strings.TrimSpace(sv))
			}
		}
	case string:
		for _, part := range strings.Split(v, ",") {
			if sv := strings.TrimSpace(part); sv != "" {
				queue = append(queue, sv)
			}
		}
	}
	if len(queue) == 0 {
		if pending != nil {
			return pending.await
		}
		return nil
	}

	var mu sync.Mutex
	idx := 0
	return func(ctx context.Context, _ string, options []flow.Choice) (string, error) {
		if len(options) == 0 {
			return "", core.NewError(core.CodeFlowNodeFailed, "no options to choose from")
		}
		mu.Lock()
		exhausted := idx >= len(queue)
		answer := ""
		if !exhausted {
			answer = queue[idx]
			idx++
		}
		mu.Unlock()

		if exhausted {
			// The caller queued fewer answers than there are choose nodes. Fall
			// back to the interactive channel when one exists; otherwise take the
			// first option so a headless run still finishes.
			if pending != nil {
				return pending.await(ctx, "", options)
			}
			return options[0].Value, nil
		}
		if strings.HasPrefix(answer, "!") {
			return "", core.NewError(core.CodeToolDenied, "%s", strings.TrimPrefix(answer, "!"))
		}
		return answer, nil
	}
}

// streamFlow runs a flow and forwards every flow event as an SSE frame,
// finishing with a `result` frame carrying the RunResult.
//
// The stream must not be hijacked by the flow's own long-running work: events are
// written as they arrive, and the final frame carries the same payload the
// non-streaming endpoint returns so a client can treat both paths identically.
func (s *Server) streamFlow(w http.ResponseWriter, r *http.Request, flowName string, input map[string]any, runID string, chooser func(context.Context, string, []flow.Choice) (string, error)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "streaming unsupported by this ResponseWriter")
		return
	}
	openSSE(w)
	flusher.Flush()

	ctx, cancel := contextFromRequest(r)
	defer cancel()

	// Announce the run id first. A viewer needs it to POST a choose answer back
	// to this specific run; without it, the controls it renders cannot be wired
	// to anything.
	writeSSE(w, "run.start", map[string]any{"runId": runID, "flow": flowName})
	flusher.Flush()

	onEvent := func(ev core.Event) {
		// Stamp every frame with the run id so a client that attached late (or
		// reconnected) still knows which run an event belongs to.
		data := ev.Data
		if data == nil {
			data = map[string]any{}
		}
		if _, ok := data["runId"]; !ok {
			data["runId"] = runID
		}
		writeSSE(w, string(ev.Type), data)
		flusher.Flush()
	}

	result, err := s.loop.RunFlow(ctx, flowName, input, runtime.FlowOptions{
		RunID:   runID,
		Chooser: chooser,
		OnEvent: func(ev core.Event) {
			onEvent(ev)
		},
	})
	if err != nil {
		writeSSE(w, "error", map[string]any{
			"code": string(core.CodeOf(err)), "message": err.Error(),
		})
		flusher.Flush()
		return
	}
	writeSSE(w, "result", result)
	flusher.Flush()
}
