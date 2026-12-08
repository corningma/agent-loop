package server

import (
	"context"
	"strings"
	"sync"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
)

// pendingChoices lets an HTTP caller answer a choose node while the flow is
// still running.
//
// Protocol: the SSE stream emits `choice.requested` with the option list, the
// browser POSTs one answer to the answers endpoint, and await unblocks. A queue
// in input.__choices short-circuits this for scripted runs; both paths end in
// the same validation (the answer must be one of the presented options).
type pendingChoices struct {
	mu sync.Mutex
	// waiting is non-nil while a choose node is blocked.
	waiting chan answerEnvelope
	// active mirrors waiting != nil for fast rejection without touching the chan.
	active bool
	opts   []string
}

type answerEnvelope struct {
	value string
	err   error
}

func newPendingChoices() *pendingChoices { return &pendingChoices{} }

// await blocks until the caller answers or the context ends.
func (p *pendingChoices) await(ctx context.Context, _ string, options []flow.Choice) (string, error) {
	if len(options) == 0 {
		return "", core.NewError(core.CodeFlowNodeFailed, "no options to choose from")
	}
	allowed := make([]string, 0, len(options))
	for _, o := range options {
		allowed = append(allowed, o.Value)
	}

	p.mu.Lock()
	// Buffered so an answer that lands just before await starts is not lost.
	p.waiting = make(chan answerEnvelope, 1)
	p.active = true
	p.opts = allowed
	ch := p.waiting
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.active = false
		p.opts = nil
		p.waiting = nil
		p.mu.Unlock()
	}()

	select {
	case env := <-ch:
		if env.err != nil {
			return "", env.err
		}
		return env.value, nil
	case <-ctx.Done():
		return "", core.AbortError("awaiting choice")
	}
}

// answer delivers a choice.
//
// Returns accepted=false when nothing is waiting, so the handler can respond 409
// instead of pretending the answer was taken. A stale browser tab must not be
// able to answer a question that already closed.
func (p *pendingChoices) answer(value string) (bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return false, core.NewError(core.CodeValidationFailed, "answer is empty")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active || p.waiting == nil {
		return false, nil
	}

	// Validate against the options actually presented: accepting an arbitrary
	// string would let a stale UI book something never shown.
	valid := false
	for _, o := range p.opts {
		if o == value {
			valid = true
			break
		}
	}
	if !valid {
		return false, core.NewError(core.CodeValidationFailed,
			"%q is not one of the presented options", value)
	}

	select {
	case p.waiting <- answerEnvelope{value: value}:
		return true, nil
	default:
		return false, nil // a concurrent answer already filled the buffer
	}
}

// --- per-run registry ------------------------------------------------------

func (s *Server) registerPending(runID string) *pendingChoices {
	pc := newPendingChoices()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[runID] = pc
	return pc
}

func (s *Server) lookupPending(runID string) *pendingChoices {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[runID]
}

func (s *Server) clearPending(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, runID)
}
