package core_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/corningma/agent-loop/core"
)

func TestErrorCarriesCodeAndUnwraps(t *testing.T) {
	inner := errors.New("inner cause")
	err := core.Wrap(core.CodeToolExecutionError, inner, "tool failed")

	if core.CodeOf(err) != core.CodeToolExecutionError {
		t.Errorf("code = %s", core.CodeOf(err))
	}
	if !strings.Contains(err.Error(), "tool failed") || !strings.Contains(err.Error(), "inner cause") {
		t.Errorf("message = %q", err.Error())
	}
	if !errors.Is(err, inner) {
		t.Error("Unwrap chain broken")
	}
}

func TestCodeOfDefaultsToInternal(t *testing.T) {
	if core.CodeOf(errors.New("plain")) != core.CodeInternal {
		t.Error("plain errors must map to INTERNAL")
	}
	if core.CodeOf(nil) != core.CodeInternal {
		t.Error("nil must map to INTERNAL")
	}
}

func TestFromPreservesAnExistingAgentError(t *testing.T) {
	original := core.NewError(core.CodeBudgetExceeded, "out of budget")
	wrapped := core.From(original, core.CodeInternal, "other")
	if wrapped.Code != core.CodeBudgetExceeded {
		t.Errorf("code = %s", wrapped.Code)
	}
}

func TestEventBusStampsIncreasingSequence(t *testing.T) {
	bus := core.NewEventBus("run_1", core.SystemClock{}, 100)

	var mu sync.Mutex
	var seqs []int
	bus.Subscribe(func(ev core.Event) {
		mu.Lock()
		seqs = append(seqs, ev.Seq)
		mu.Unlock()
	})

	bus.Emit(core.EventRunStart, -1, map[string]any{"a": 1})
	bus.Emit(core.EventTurnStart, 1, nil)
	bus.Emit(core.EventRunFinish, -1, map[string]any{"b": 2})

	mu.Lock()
	defer mu.Unlock()
	if len(seqs) != 3 || seqs[0] != 1 || seqs[2] != 3 {
		t.Fatalf("seqs = %v", seqs)
	}
}

func TestEventBusIsolatesPanickingListeners(t *testing.T) {
	bus := core.NewEventBus("run", core.SystemClock{}, 10)
	bus.Subscribe(func(ev core.Event) { panic("listener exploded") })

	delivered := false
	bus.Subscribe(func(ev core.Event) { delivered = true })

	bus.Emit(core.EventRunStart, -1, nil)
	if !delivered {
		t.Error("a panicking listener must not stop later listeners")
	}
}

func TestEventBusUnsubscribe(t *testing.T) {
	bus := core.NewEventBus("run", core.SystemClock{}, 10)
	count := 0
	off := bus.Subscribe(func(ev core.Event) { count++ })

	bus.Emit(core.EventLog, -1, nil)
	off()
	off() // idempotent
	bus.Emit(core.EventLog, -1, nil)

	if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
}

func TestEventBusReplayBufferIsBounded(t *testing.T) {
	bus := core.NewEventBus("run", core.SystemClock{}, 3)
	for i := 0; i < 10; i++ {
		bus.Emit(core.EventLog, -1, map[string]any{"i": i})
	}
	events := bus.Events()
	if len(events) != 3 {
		t.Fatalf("buffer = %d entries", len(events))
	}
	if events[2].Data["i"] != 9 {
		t.Errorf("last event = %v", events[2].Data)
	}
}

func TestWithRetryStopsOnNonRetryable(t *testing.T) {
	attempts := 0
	err := core.WithRetry(context.Background(), core.RetryPolicy{Attempts: 5, Base: time.Millisecond}, func(n int) error {
		attempts++
		return core.NewError(core.CodeProviderError, "hard fail").WithRetryable(false)
	}, core.RetryHooks{})

	if err == nil {
		t.Fatal("expected an error")
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 for a non-retryable error", attempts)
	}
}

func TestWithRetryExhaustsAttempts(t *testing.T) {
	attempts := 0
	err := core.WithRetry(context.Background(), core.RetryPolicy{Attempts: 3, Base: time.Millisecond}, func(n int) error {
		attempts++
		return core.NewError(core.CodeProviderError, "transient").WithRetryable(true)
	}, core.RetryHooks{})

	if err == nil {
		t.Fatal("expected an error")
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestWithRetryStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	cancel()

	err := core.WithRetry(ctx, core.RetryPolicy{Attempts: 5}, func(n int) error {
		attempts++
		return core.NewError(core.CodeProviderError, "x").WithRetryable(true)
	}, core.RetryHooks{})

	if err == nil {
		t.Fatal("expected an aborted error")
	}
	if attempts != 0 {
		t.Errorf("attempts = %d, a cancelled context must not call fn", attempts)
	}
}

func TestWithTimeoutReportsTimeout(t *testing.T) {
	err := core.WithTimeout(context.Background(), 20*time.Millisecond, "slow op", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if core.CodeOf(err) != core.CodeTimeout {
		t.Errorf("code = %s (%v)", core.CodeOf(err), err)
	}
	if !strings.Contains(err.Error(), "slow op") {
		t.Errorf("label missing: %v", err)
	}
}

func TestWithTimeoutDistinguishesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := core.WithTimeout(ctx, time.Second, "op", func(c context.Context) error {
		<-c.Done()
		return c.Err()
	})
	if !core.IsAborted(err) {
		t.Errorf("err = %v, want an abort", err)
	}
}

func TestEstimateTokensHandlesCJK(t *testing.T) {
	ascii := core.EstimateTokensShim(strings.Repeat("a", 400))
	cjk := core.EstimateTokensShim(strings.Repeat("中", 100))
	if ascii < 90 || ascii > 110 {
		t.Errorf("ascii estimate = %d, want ~100", ascii)
	}
	if cjk < 90 || cjk > 110 {
		t.Errorf("cjk estimate = %d, want ~100", cjk)
	}
}

func TestNewIDIsPrefixedAndUnique(t *testing.T) {
	a := core.NewID("run")
	b := core.NewID("run")
	if !strings.HasPrefix(a, "run_") {
		t.Errorf("id = %q", a)
	}
	if a == b {
		t.Error("ids must be unique")
	}
}
