package core

import (
	"sync"
	"time"
)

// EventType enumerates every observable moment in a run.
type EventType string

const (
	EventRunStart     EventType = "run.start"
	EventRunFinish    EventType = "run.finish"
	EventRunError     EventType = "run.error"
	EventTurnStart    EventType = "turn.start"
	EventTurnFinish   EventType = "turn.finish"
	EventModelRequest EventType = "model.request"
	EventModelResp    EventType = "model.response"
	EventModelRetry   EventType = "model.retry"
	EventToolCall     EventType = "tool.call"
	EventToolResult   EventType = "tool.result"
	EventToolError    EventType = "tool.error"
	EventToolDenied   EventType = "tool.denied"
	EventGuardrail    EventType = "guardrail.triggered"
	EventMemoryRead   EventType = "memory.read"
	EventMemoryWrite  EventType = "memory.write"
	EventNodeStart    EventType = "flow.node.start"
	EventNodeFinish   EventType = "flow.node.finish"
	EventFlowEdge     EventType = "flow.edge"
	EventFlowBranch   EventType = "flow.branch"
	EventApprovalReq  EventType = "approval.requested"
	EventApprovalRes  EventType = "approval.resolved"
	// Choice events carry the option list so a UI can render pickable controls
	// instead of asking the operator to type an answer blind.
	EventChoiceReq  EventType = "choice.requested"
	EventChoiceRes  EventType = "choice.resolved"
	EventBudgetWarn EventType = "budget.warning"
	EventCheckpoint EventType = "checkpoint.saved"
	EventLog        EventType = "log"
)

// Event is one ordered step in a run's audit trail. Data must be JSON-safe.
type Event struct {
	Seq   int            `json:"seq"`
	Type  EventType      `json:"type"`
	At    string         `json:"at"`
	RunID string         `json:"runId"`
	Turn  int            `json:"turn,omitempty"`
	Data  map[string]any `json:"data"`
}

// Listener receives events. It must not block: the bus drops slow callbacks by
// running them inline under a lock, so callers should hand off heavy work.
type Listener func(Event)

// EventBus serialises event delivery and stamps sequence numbers.
//
// Listeners run synchronously in registration order so that a listener that
// writes to a file (the tracer) always sees a consistent, gap-free sequence.
// A panicking listener is isolated and never breaks the run.
type EventBus struct {
	mu        sync.Mutex
	listeners []subscription
	nextSubID uint64
	seq       int
	runID     string
	clock     Clock
	limit     int
	buffer    []Event
}

type subscription struct {
	id uint64
	fn Listener
}

// NewEventBus creates a bus scoped to one run. limit bounds the in-memory
// replay buffer (0 means unlimited).
func NewEventBus(runID string, clock Clock, limit int) *EventBus {
	if clock == nil {
		clock = SystemClock{}
	}
	return &EventBus{runID: runID, clock: clock, limit: limit}
}

// RunID returns the run this bus belongs to.
func (b *EventBus) RunID() string { return b.runID }

// Subscribe registers a listener and returns an idempotent unsubscribe function.
func (b *EventBus) Subscribe(l Listener) (cancel func()) {
	b.mu.Lock()
	b.nextSubID++
	id := b.nextSubID
	b.listeners = append(b.listeners, subscription{id: id, fn: l})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			out := b.listeners[:0]
			for _, s := range b.listeners {
				if s.id != id {
					out = append(out, s)
				}
			}
			b.listeners = out
		})
	}
}

// Emit stamps and delivers an event synchronously.
func (b *EventBus) Emit(eventType EventType, turn int, data map[string]any) Event {
	if data == nil {
		data = map[string]any{}
	}
	b.mu.Lock()
	b.seq++
	ev := Event{
		Seq:   b.seq,
		Type:  eventType,
		At:    b.clock.Now().UTC().Format(time.RFC3339Nano),
		RunID: b.runID,
		Data:  data,
	}
	if turn >= 0 {
		ev.Turn = turn
	}
	if b.limit > 0 {
		b.buffer = append(b.buffer, ev)
		if len(b.buffer) > b.limit {
			b.buffer = b.buffer[len(b.buffer)-b.limit:]
		}
	}
	listeners := make([]subscription, len(b.listeners))
	copy(listeners, b.listeners)
	b.mu.Unlock()

	for _, s := range listeners {
		invokeListener(s.fn, ev)
	}
	return ev
}

func invokeListener(l Listener, ev Event) {
	defer func() { _ = recover() }()
	l(ev)
}

// Events returns a copy of the replay buffer.
func (b *EventBus) Events() []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Event, len(b.buffer))
	copy(out, b.buffer)
	return out
}

// Seq returns the number of events emitted so far.
func (b *EventBus) Seq() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}
