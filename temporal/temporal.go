// Package temporal runs agent-loop flows on Temporal.
//
// # Why the whole flow is ONE Activity
//
// The obvious design — map each flow node to a Temporal workflow step — is not
// possible with the current flow model, and pretending otherwise produces a
// system that silently corrupts on replay:
//
//	flow.Node.Run       func(ctx *Context) (any, error)   // transform logic
//	flow.Node.When      func(ctx *Context) bool          // branch conditions
//	flow.Node.NextFunc  func(output any, ctx *Context) string
//	flow.Node.While     func(last any, ctx *Context) bool
//	flow.Node.Items     func(ctx *Context) []any
//
// Those are Go closures. Temporal must deterministically REPLAY a workflow: it
// re-executes the workflow function against the event history and requires the
// same decisions every time. A closure is opaque to that history, so on replay
// (different process, hours later) the executor could take a different branch.
//
// So this package takes the honest option: Temporal owns durability, retry,
// scheduling and observability of the *run*; the flow itself executes inside a
// single Activity. What that buys:
//
//   - crash-safe: if the worker dies, Temporal re-dispatches the Activity
//   - resumable: the flow checkpoints a Cursor per node, so a re-dispatch
//     continues from the last completed node instead of starting over
//     (Loop.RunFlow with FlowOptions.Resume)
//   - long-running: HeartbeatTimeout plus per-node heartbeats keep a multi-hour
//     generation loop alive
//   - observable: flow events are forwarded as heartbeat details
//
// What you do NOT get, and should not expect here:
//
//   - per-node rows in the Temporal UI timeline (a run is one span)
//   - Temporal-level per-node retry policy (the flow's own Retry runs first)
//   - branch decisions made by Temporal (they stay inside the Activity)
//
// Per-node Temporal steps would require declarative flow nodes (expressions
// instead of closures) so branch conditions are replayable. That is a flow-model
// change, not an integration change.
package temporal

import (
	"context"
	"fmt"
	"time"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
	"github.com/enterprise/agentloop/runtime"
	"go.temporal.io/sdk/activity"
	temporalsdk "go.temporal.io/sdk/temporal"
	temporalworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// TaskQueue is the default Temporal task queue.
const TaskQueue = "agent-loop"

// ActivityRunFlow is the registered activity name.
//
// Activity names are part of the wire protocol: renaming one breaks in-flight
// workflows, so it is a constant rather than a literal.
const ActivityRunFlow = "AgentLoop.RunFlow"

// Inputs is the workflow input. Everything the Activity needs must live here
// because the Activity may run on a different worker process.
type Inputs struct {
	Flow string `json:"flow"`
	// Input is the flow input map.
	Input map[string]any `json:"input,omitempty"`
	// RunID ties this workflow to a checkpoint. Empty uses the workflow id,
	// which makes retries of the same workflow resume the same run.
	RunID string `json:"runId,omitempty"`
	// Resume continues from RunID's checkpoint instead of restarting.
	Resume bool `json:"resume,omitempty"`
	// ApprovalTimeout bounds one human-approval wait. Zero denies immediately.
	ApprovalTimeout time.Duration `json:"approvalTimeout,omitempty"`
}

// Outputs is the workflow result.
type Outputs struct {
	Status string `json:"status"`
	Result any    `json:"result,omitempty"`
	// Outputs holds every node output keyed by node id.
	Outputs map[string]any    `json:"outputs,omitempty"`
	Trace   []flow.TraceEntry `json:"trace,omitempty"`
	Error   *flow.RunError    `json:"error,omitempty"`
	// DurationMs is the wall clock of the flow itself.
	DurationMs int64 `json:"durationMs"`
}

// FlowWorkflow runs one agent-loop flow as a durable Activity.
//
// It is a thin wrapper on purpose: keeping every orchestration decision inside
// the flow is exactly what makes replay deterministic, because the workflow
// body contains no decisions at all.
func FlowWorkflow(ctx workflow.Context, in Inputs) (*Outputs, error) {
	if in.Flow == "" {
		return nil, fmt.Errorf("flow name is required")
	}
	runID := in.RunID
	if runID == "" {
		runID = workflow.GetInfo(ctx).WorkflowExecution.ID
	}

	logger := workflow.GetLogger(ctx)
	logger.Info("agent-loop flow started", "flow", in.Flow, "runId", runID, "resume", in.Resume)

	// HeartbeatTimeout is what keeps a multi-hour loop alive: while the Activity
	// heartbeats, Temporal will not consider it dead and will not start a
	// duplicate attempt.
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 4 * time.Hour,
		HeartbeatTimeout:    60 * time.Second,
		// Deliberately modest retries: the flow already retries per node, and
		// re-running an expensive generation loop on every transient error would
		// burn budget. This policy is for worker crashes.
		RetryPolicy: &temporalsdk.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    4,
		},
	})

	var out Outputs
	if err := workflow.ExecuteActivity(ctx, ActivityRunFlow, activityInput{Inputs: in, RunID: runID}).Get(ctx, &out); err != nil {
		return nil, err
	}

	logger.Info("agent-loop flow finished", "flow", in.Flow, "runId", runID, "status", out.Status)
	return &out, nil
}

// activityInput crosses the Activity boundary. It is separate from Inputs so the
// workflow input shape can evolve without changing the wire format.
type activityInput struct {
	Inputs
	RunID string `json:"resolvedRunId"`
}

// Activities holds the dependencies one Activity invocation needs.
type Activities struct {
	// Loop is the assembled runtime. It is a process-level singleton, so the
	// Activity must be registered on the worker that built it.
	Loop *runtime.Loop
	// Events receives flow events (logging, metrics). Optional.
	Events core.Listener
	// Approver resolves human-approval nodes. Nil denies with a clear error,
	// which is safer than blocking a worker forever.
	Approver func(ctx context.Context, question string) (bool, error)
}

// RunFlow executes the flow. Registered as ActivityRunFlow.
//
// Resume: when Inputs.Resume is set and a checkpoint exists, the flow continues
// from the last completed node, so a Temporal re-dispatch after a crash does not
// redo finished work.
func (a *Activities) RunFlow(ctx context.Context, in activityInput) (*Outputs, error) {
	if a.Loop == nil {
		return nil, core.NewError(core.CodeInternal, "temporal activity has no runtime.Loop wired")
	}

	// Heartbeats only make sense inside a real Activity context. Direct calls
	// (unit tests, in-process use) have no Activity info, and RecordHeartbeat
	// panics there, so gate on it rather than crashing the caller.
	stop := make(chan struct{})
	defer close(stop)
	if activity.IsActivity(ctx) {
		go heartbeatForever(ctx, in.RunID, in.Flow, stop)
	}

	opts := runtime.FlowOptions{
		RunID:  in.RunID,
		Resume: in.Resume,
		OnEvent: func(ev core.Event) {
			// Heartbeat details are the closest thing to per-node visibility this
			// single-Activity design can offer, and they are queryable.
			// Guarded: this also runs in direct (non-Activity) invocations.
			func() {
				defer func() { _ = recover() }()
				activity.RecordHeartbeat(ctx, map[string]any{
					"event": ev.Type,
					"node":  ev.Data["node"],
				})
			}()
			if a.Events != nil {
				a.Events(ev)
			}
		},
		Approver: a.approver(in.ApprovalTimeout),
	}

	res, err := a.Loop.RunFlow(ctx, in.Flow, in.Input, opts)
	if err != nil {
		return nil, err
	}
	return &Outputs{
		Status:     res.Status,
		Result:     res.Result,
		Outputs:    res.Outputs,
		Trace:      res.Trace,
		Error:      res.Error,
		DurationMs: res.DurationMs,
	}, nil
}

// approver returns the callback human-approval nodes use.
//
// Temporal has no "wait for a signal from inside an Activity" primitive. Blocking
// would pin a worker slot indefinitely, so the default denies with an actionable
// message. Wire a real channel (Slack, ticketing, or a signals sub-workflow) here.
func (a *Activities) approver(timeout time.Duration) func(context.Context, string) (bool, error) {
	if a.Approver != nil {
		return a.Approver
	}
	return func(ctx context.Context, question string) (bool, error) {
		return false, core.NewError(core.CodeToolDenied,
			"human approval %q is not configured in this Temporal worker; "+
				"set Activities.Approver or avoid human-approval nodes", question)
	}
}

// heartbeatForever keeps the Activity alive while the flow runs.
//
// RecordHeartbeat panics outside an Activity context, so every call is wrapped:
// a heartbeat failure must never kill a run that is otherwise making progress.
func heartbeatForever(ctx context.Context, runID, flowName string, stop <-chan struct{}) {
	beat := func(detail map[string]any) {
		defer func() { _ = recover() }()
		activity.RecordHeartbeat(ctx, detail)
	}
	beat(map[string]any{"phase": "start", "runId": runID, "flow": flowName})
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			beat(map[string]any{"phase": "running", "runId": runID, "flow": flowName})
		}
	}
}

// RegisterWorker registers the workflow and its Activity on a worker. The caller
// still owns the worker lifecycle (worker.Start/Stop).
func RegisterWorker(w temporalworker.Worker, acts *Activities) {
	w.RegisterWorkflow(FlowWorkflow)
	// The name must match what FlowWorkflow schedules: the SDK's default name is
	// the method name ("RunFlow"), so registering under ActivityRunFlow without
	// this option produces "unable to find activityType" at runtime.
	w.RegisterActivityWithOptions(acts.RunFlow, activity.RegisterOptions{
		Name: ActivityRunFlow,
	})
}
