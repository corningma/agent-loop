package runtime

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
	"github.com/enterprise/agentloop/guardrail"
	"github.com/enterprise/agentloop/memory"
	"github.com/enterprise/agentloop/model"
	"github.com/enterprise/agentloop/runner"
	"github.com/enterprise/agentloop/tool"
)

// Loop is the public facade. Applications talk to this type only.
type Loop struct {
	Config    *config.Config
	Root      string
	Tools     *tool.Registry
	Flows     *flow.Registry
	Models    *model.ModelRegistry
	Providers *model.ProviderRegistry
	Router    *model.Router

	logger     core.Logger
	guardrails *guardrail.Pipeline
	store      memory.RunStore
	longTerm   memory.LongTermStore
	approvals  runner.ApprovalFunc
	tracer     *Tracer
	// template is the per-run event bus factory, exposed for tests.
	listeners []core.Listener
	// skills resolves agent.skills into prompt blocks.
	skills *skillIndex
	// closers release process-level resources (MCP child processes).
	closers []func()
	mu      sync.Mutex
}

// Options configures the facade.
type Options struct {
	Config     *config.Config
	Logger     core.Logger
	Tools      *tool.Registry
	Flows      *flow.Registry
	Guardrails []guardrail.Guardrail
	Store      memory.RunStore
	LongTerm   memory.LongTermStore
	Approvals  runner.ApprovalFunc
	Tracer     *Tracer
	Router     *model.Router
	ModelsReg  *model.ModelRegistry
	Providers  *model.ProviderRegistry
	Listeners  []core.Listener
	// skills resolves agent.skills names to prompt blocks.
	skills *skillIndex
	// closers release resources owned by the assembly path (MCP child
	// processes). Loop.Close runs them.
	closers []func()
}

// New assembles a Loop from ready-made parts (see runtime.Build for the
// configuration-driven path).
func New(opts Options) *Loop {
	router := opts.Router
	if router == nil && opts.ModelsReg != nil && opts.Providers != nil {
		router = model.NewRouter(opts.ModelsReg, opts.Providers)
	}
	return &Loop{
		Config:     opts.Config,
		Root:       opts.Config.Root,
		Tools:      opts.Tools,
		Flows:      opts.Flows,
		Models:     opts.ModelsReg,
		Providers:  opts.Providers,
		Router:     router,
		logger:     opts.Logger,
		guardrails: guardrail.NewPipeline(opts.Guardrails, nil),
		store:      opts.Store,
		longTerm:   opts.LongTerm,
		skills:     opts.skills,
		approvals:  opts.Approvals,
		tracer:     opts.Tracer,
		listeners:  opts.Listeners,
	}
}

// Logger exposes the configured logger.
func (l *Loop) Logger() core.Logger { return l.logger }

// RunConfig carries per-run overrides.
type RunOptions struct {
	RunID   string
	OnEvent core.Listener
}

// Run executes one agent to completion.
//
// agentID may carry a model override written as "agent@model". This lets a flow
// node pick a cheaper or stronger model without defining a second agent, and it
// keeps the CallAgent signature unchanged (no ripple through flow/).
func (l *Loop) Run(ctx context.Context, agentID string, input runner.Input, opts RunOptions) (*runner.Result, error) {
	baseID, modelOverride := splitAgentModel(agentID)
	agent, ok := l.Config.AgentByID(baseID)
	if !ok {
		return nil, core.NewError(core.CodeConfigInvalid,
			"unknown agent %q (configured: %s)", baseID, l.agentIDs())
	}
	if modelOverride != "" {
		// Validate at use time so a typo in a node's model: field fails the node
		// with the list of known models, instead of surfacing as a provider error
		// deep inside a run.
		if _, ok := l.Config.ModelByID(modelOverride); !ok {
			return nil, core.NewError(core.CodeConfigInvalid,
				"agent %q: model override %q is not defined (known: %s)",
				baseID, modelOverride, l.modelIDs())
		}
		agent.Model = modelOverride
	}

	runID := opts.RunID
	if runID == "" {
		runID = core.NewID("run")
	}

	// Mount the agent's skills into the prompt. Done per run rather than at build
	// time because the prompt is resolved after the agent lookup, and because a
	// config reload (new Loop) must pick up edited SKILL.md files.
	systemPrompt, spErr := l.skills.withSkills(agent)
	if spErr != nil {
		return nil, spErr
	}

	bus := core.NewEventBus(runID, core.SystemClock{}, 500)
	l.attachListeners(bus, opts.OnEvent)
	pipeline := l.pipelineFor(agent, bus)

	budget := config.ResolveBudget(l.Config.Defaults.Budget, agent.Budget)
	retryCfg := config.ResolveRetry(l.Config.Defaults.Retry, agent.Retry)
	policy := config.ResolvePolicy(l.Config.Defaults.Policy, agent.Policy)

	// A per-run runner keeps no shared mutable state, so runs are goroutine-safe.
	r := runner.New(runner.Options{
		AgentID:         agent.ID,
		Model:           agent.Model,
		SystemPrompt:    systemPrompt,
		Tools:           l.Tools,
		ToolNames:       agent.Tools,
		Policy:          policy,
		Budget:          budget,
		Retry:           toRetryPolicy(retryCfg),
		Guardrails:      pipelineAdapter{pipeline: pipeline},
		Logger:          l.logger.With(map[string]any{"runId": runID, "agent": agent.ID}),
		Events:          bus,
		Config:          l.Config.Custom,
		Approvals:       l.approvals,
		Store:           l.store,
		Temperature:     agent.Temperature,
		MaxOutputTokens: agent.MaxOutputTokens,
		Compact: memory.CompactOptions{
			Strategy:      l.Config.Memory.Strategy,
			KeepLastTurns: l.Config.Memory.KeepLastTurns,
			MaxTokens:     l.Config.Memory.CompactAfterTokens,
		},
	}, l.Router)
	r.SetModelChain(l.modelChain)

	return r.Run(ctx, runID, input), nil
}

// FlowOptions carries per-flow-run overrides.
type FlowOptions struct {
	RunID    string
	OnEvent  core.Listener
	Approver func(ctx context.Context, question string) (bool, error)
	// Chooser answers a choose node: it presents options and returns the picked
	// Value. Nil means "no interactive channel", so a choose node falls back to
	// its configured default or fails.
	Chooser func(ctx context.Context, question string, options []flow.Choice) (string, error)
	// Resume continues from a checkpoint instead of starting over.
	Resume bool
}

// RunFlow executes a flow graph.
func (l *Loop) RunFlow(ctx context.Context, flowName string, input map[string]any, opts FlowOptions) (*flow.RunResult, error) {
	runID := opts.RunID
	if runID == "" {
		runID = core.NewID("flowrun")
	}

	bus := core.NewEventBus(runID, core.SystemClock{}, 500)
	l.attachListeners(bus, opts.OnEvent)

	approver := opts.Approver
	if approver == nil && l.approvals != nil {
		approver = func(ctx context.Context, question string) (bool, error) {
			return l.approvals(ctx, runner.ApprovalRequest{
				RunID: runID, ToolName: "human-approval", Reason: question,
			})
		}
	}

	fctx := &flow.Context{
		Ctx:     ctx,
		RunID:   runID,
		Input:   input,
		Outputs: map[string]any{},
		State:   map[string]any{},
		Logger:  l.logger.With(map[string]any{"runId": runID, "flow": flowName}),
		Events:  bus,
		Config:  l.Config.Custom,
		CallAgent: func(ctx context.Context, agentID, message string, inputs map[string]any) (*runner.Result, error) {
			merged := map[string]any{}
			for k, v := range input {
				merged[k] = v
			}
			for k, v := range inputs {
				merged[k] = v
			}
			return l.Run(ctx, agentID, runner.Input{Message: message, Inputs: merged}, RunOptions{})
		},
		CallTool: func(ctx context.Context, name string, args map[string]any) (any, string, error) {
			def, err := l.Tools.Get(name)
			if err != nil {
				return nil, "", err
			}
			state := map[string]any{}
			tctx := &tool.Context{
				Ctx: ctx, RunID: runID, AgentID: "flow:" + flowName,
				Logger: l.logger, Events: bus, State: state,
				Config: l.Config.Custom, Inputs: input,
			}
			res, err := def.Execute(tctx, args)
			if err != nil {
				return nil, "", err
			}
			if res.IsError {
				return res.Data, res.Content, core.NewError(core.CodeToolExecutionError, "%s", res.Content)
			}
			return res.Data, res.Content, nil
		},
		Approve: approver,
		Choose:  opts.Chooser,
	}

	exec := flow.NewExecutor(l.Flows)

	// Resume support: RunFlow already checkpoints a Cursor after every node, but
	// there was no way to actually resume from it. Any durable engine (Temporal,
	// a queue, a cron retry) needs this, so wire it here rather than only in an
	// integration.
	var resumeFrom *flow.ResumeState
	if opts.Resume {
		snap, snapErr := l.Snapshot(runID)
		if snapErr != nil {
			return nil, snapErr
		}
		if snap == nil {
			return nil, core.NewError(core.CodeCheckpointInvalid, "no checkpoint for flow run %q", runID)
		}
		if snap.FlowName != "" && snap.FlowName != flowName {
			return nil, core.NewError(core.CodeCheckpointInvalid,
				"checkpoint %q belongs to flow %q, not %q", runID, snap.FlowName, flowName)
		}
		if snap.Cursor != nil {
			resumeFrom = &flow.ResumeState{
				NodeID:  snap.Cursor.NodeID,
				Visits:  snap.Cursor.Visits,
				Outputs: snap.Cursor.Outputs,
			}
			// Cursor.NodeID is the node that *just finished*; the executor treats
			// RunInput.Resume.NodeID as "restart here", so re-running it is safe
			// only for idempotent nodes. Advance to the recorded successor when
			// the checkpoint stored one, otherwise re-run the node itself.
			if next := snap.Cursor.Next; next != "" {
				resumeFrom.NodeID = next
			}
		}
	}

	if l.Config.Memory.Persists() && l.store != nil {
		exec.OnNodeComplete = func(fctx *flow.Context, nodeID, next string, output any, visits map[string]int, outputs map[string]any) {
			snap := &memory.Snapshot{
				Version:   1,
				RunID:     runID,
				AgentID:   "flow:" + flowName,
				FlowName:  flowName,
				Status:    "running",
				CreatedAt: core.SystemClock{}.Now().UTC().Format("2006-01-02T15:04:05Z07:00"),
				UpdatedAt: core.SystemClock{}.Now().UTC().Format("2006-01-02T15:04:05Z07:00"),
				Messages:  []model.Message{},
				State:     map[string]any{},
				Cursor:    &memory.Cursor{NodeID: nodeID, Next: next, Visits: visits, Outputs: outputs},
			}
			_ = l.store.Save(snap)
		}
	}

	res, err := exec.Run(fctx, flowName, flow.RunInput{RunID: runID, Input: input, Resume: resumeFrom})
	if err != nil {
		return nil, err
	}
	if bus != nil {
		bus.Emit(core.EventRunFinish, -1, map[string]any{
			"flow": flowName, "status": res.Status, "durationMs": res.DurationMs,
		})
	}
	return res, nil
}

// Resume replays a persisted run by re-running the agent with its history.
func (l *Loop) Resume(ctx context.Context, runID string, input runner.Input, opts RunOptions) (*runner.Result, error) {
	if l.store == nil {
		return nil, core.NewError(core.CodeCheckpointInvalid, "run persistence is disabled")
	}
	snap, err := l.store.Load(runID)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, core.NewError(core.CodeCheckpointInvalid, "no checkpoint for run %q", runID)
	}
	if input.Message == "" {
		for i := len(snap.Messages) - 1; i >= 0; i-- {
			if snap.Messages[i].Role == model.RoleUser {
				input.Message = snap.Messages[i].Content
				break
			}
		}
	}
	if input.Meta == nil {
		input.Meta = map[string]any{"resumedFrom": runID}
	}
	opts.RunID = runID
	return l.Run(ctx, snap.AgentID, input, opts)
}

// Snapshot returns the persisted state of a run.
func (l *Loop) Snapshot(runID string) (*memory.Snapshot, error) {
	if l.store == nil {
		return nil, core.NewError(core.CodeCheckpointInvalid, "run persistence is disabled")
	}
	return l.store.Load(runID)
}

// ListRuns returns persisted run ids.
func (l *Loop) ListRuns() ([]string, error) {
	if l.store == nil {
		return nil, nil
	}
	return l.store.List()
}

// Remember stores a long-term note.
func (l *Loop) Remember(entry memory.LongTermEntry) (memory.LongTermEntry, error) {
	if l.longTerm == nil {
		return memory.LongTermEntry{}, core.NewError(core.CodeConfigInvalid, "long-term memory is disabled")
	}
	return l.longTerm.Add(entry)
}

// Recall searches long-term memory.
func (l *Loop) Recall(query string, limit int) ([]memory.LongTermEntry, error) {
	if l.longTerm == nil {
		return nil, nil
	}
	return l.longTerm.Search(query, limit)
}

// Check runs text through the guardrail pipeline standalone.
func (l *Loop) Check(ctx context.Context, text string, stage config.GuardrailStage) (string, error) {
	if stage == "" {
		stage = config.StageInput
	}
	res, err := l.guardrails.Run(ctx, guardrail.Subject{Stage: stage, Text: text})
	if err != nil {
		return text, err
	}
	return res.Text, nil
}

// Close flushes the tracer.
func (l *Loop) Close() error {
	// Release owned resources first: an MCP child process outliving its loop is
	// a real leak in long-running workers that rebuild the loop per deploy.
	l.mu.Lock()
	closers := l.closers
	l.closers = nil
	l.mu.Unlock()
	for _, fn := range closers {
		if fn != nil {
			fn()
		}
	}
	if l.tracer != nil {
		return l.tracer.Close()
	}
	return nil
}

func (l *Loop) attachListeners(bus *core.EventBus, extra core.Listener) {
	if l.tracer != nil {
		bus.Subscribe(l.tracer.Listener)
	}
	for _, ln := range l.listeners {
		bus.Subscribe(ln)
	}
	if extra != nil {
		bus.Subscribe(extra)
	}
	if l.Config.Observability.LogLevel == "debug" {
		bus.Subscribe(logMirror(l.logger.With(map[string]any{"stream": "event"})))
	}
}

func logMirror(logger core.Logger) core.Listener {
	return func(ev core.Event) {
		switch ev.Type {
		case core.EventToolError, core.EventRunError:
			logger.Error(string(ev.Type), ev.Data)
		case core.EventGuardrail, core.EventBudgetWarn, core.EventToolDenied:
			logger.Warn(string(ev.Type), ev.Data)
		default:
			logger.Debug(string(ev.Type), ev.Data)
		}
	}
}

func (l *Loop) pipelineFor(agent config.Agent, bus *core.EventBus) *guardrail.Pipeline {
	if len(agent.Guardrails) == 0 {
		p := guardrail.NewPipeline(nil, nil)
		for _, g := range l.guardrails.Guardrails("") {
			p.Add(g)
		}
		p.AttachEvents(bus)
		return p
	}
	// Agent-scoped listing reorders: named guardrails first.
	named := map[string]struct{}{}
	for _, id := range agent.Guardrails {
		named[id] = struct{}{}
	}
	p := guardrail.NewPipeline(nil, nil)
	for _, g := range l.guardrails.Guardrails("") {
		if _, ok := named[g.ID()]; ok {
			p.Add(g)
		}
	}
	for _, g := range l.guardrails.Guardrails("") {
		if _, ok := named[g.ID()]; !ok {
			p.Add(g)
		}
	}
	p.AttachEvents(bus)
	return p
}

func (l *Loop) agentIDs() string {
	ids := make([]string, 0, len(l.Config.Agents))
	for _, a := range l.Config.Agents {
		ids = append(ids, a.ID)
	}
	return formatIDs(ids)
}

// modelChain resolves a model plus fallbacks from the registry.
func (l *Loop) modelChain(modelID string) []config.Model {
	if l.Models == nil {
		return nil
	}
	return l.Models.Chain(modelID, 4)
}

func toRetryPolicy(cfg config.RetryConfig) core.RetryPolicy {
	policy := core.DefaultRetry()
	if cfg.Attempts > 0 {
		policy.Attempts = cfg.Attempts
	}
	if cfg.Base.Duration > 0 {
		policy.Base = cfg.Base.Duration
	}
	if cfg.Max.Duration > 0 {
		policy.Max = cfg.Max.Duration
	}
	if cfg.Jitter != nil {
		policy.Jitter = *cfg.Jitter
	}
	return policy
}

// pipelineAdapter bridges the guardrail package to the runner's local interface,
// keeping the dependency direction one-way.
type pipelineAdapter struct{ pipeline *guardrail.Pipeline }

func (p pipelineAdapter) Run(ctx context.Context, subject runner.GuardrailSubject) (runner.GuardrailResult, error) {
	res, err := p.pipeline.Run(ctx, guardrail.Subject{
		Stage:    subject.Stage,
		Text:     subject.Text,
		ToolName: subject.ToolName,
		Meta:     subject.Meta,
	})
	if err != nil {
		return runner.GuardrailResult{Text: subject.Text}, err
	}
	return runner.GuardrailResult{Text: res.Text}, nil
}

// splitAgentModel splits "agent@model" into its two parts.
//
// The '@' separator is chosen because it cannot appear in a config id
// (validName rejects it) and reads as "agent using model".
func splitAgentModel(id string) (agentID, model string) {
	if i := strings.LastIndex(id, "@"); i > 0 && i < len(id)-1 {
		return id[:i], id[i+1:]
	}
	return id, ""
}

// modelIDs lists configured model ids, for error messages.
func (l *Loop) modelIDs() string {
	ids := make([]string, 0, len(l.Config.Models))
	for _, m := range l.Config.Models {
		ids = append(ids, m.ID)
	}
	return formatIDs(ids)
}

// formatIDs renders a stable, comma-separated id list for error messages.
//
// Sorted on purpose: map/config iteration order would otherwise make the same
// error read differently between runs, which makes grepping logs unreliable.
func formatIDs(ids []string) string {
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}
