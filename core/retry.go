package core

import (
	"context"
	"errors"
	"math/rand"
	"time"
)

// RetryPolicy controls exponential backoff with jitter.
type RetryPolicy struct {
	// Attempts includes the first try. 1 disables retries.
	Attempts int
	Base     time.Duration
	Max      time.Duration
	// Jitter in [0,1) randomises each delay to avoid thundering herds.
	Jitter float64
	// Retryable overrides the error's own flag when non-nil.
	Retryable func(err error, attempt int) bool
}

// DefaultRetry is used when a config leaves retry unset.
func DefaultRetry() RetryPolicy {
	return RetryPolicy{Attempts: 3, Base: 400 * time.Millisecond, Max: 8 * time.Second, Jitter: 0.25}
}

func (p RetryPolicy) attempts() int {
	if p.Attempts < 1 {
		return 1
	}
	return p.Attempts
}

func (p RetryPolicy) delay(attempt int) time.Duration {
	base := p.Base
	if base <= 0 {
		base = 100 * time.Millisecond
	}
	exp := base
	for i := 1; i < attempt; i++ {
		exp *= 2
		if p.Max > 0 && exp >= p.Max {
			exp = p.Max
			break
		}
	}
	if p.Max > 0 && exp > p.Max {
		exp = p.Max
	}
	if p.Jitter > 0 {
		exp = time.Duration(float64(exp) * (1 + rand.Float64()*p.Jitter))
	}
	return exp
}

// RetryHooks observes retry decisions.
type RetryHooks struct {
	OnRetry func(attempt int, err error, delay time.Duration)
}

// WithRetry runs fn until it succeeds, the policy is exhausted, or ctx is done.
func WithRetry(ctx context.Context, policy RetryPolicy, fn func(attempt int) error, hooks RetryHooks) error {
	attempts := policy.attempts()
	var lastErr error

	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return AbortError("retry loop")
		}
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if IsAborted(lastErr) || errors.Is(lastErr, context.Canceled) {
			return lastErr
		}

		retryable := true
		var astErr *Error
		if errors.As(lastErr, &astErr) {
			retryable = astErr.Retryable
		}
		if policy.Retryable != nil {
			retryable = policy.Retryable(lastErr, attempt)
		}
		if !retryable || attempt == attempts {
			return lastErr
		}

		delay := policy.delay(attempt)
		if errors.As(lastErr, &astErr) && astErr.RetryAfter > 0 {
			delay = astErr.RetryAfter
		}
		if hooks.OnRetry != nil {
			hooks.OnRetry(attempt, lastErr, delay)
		}
		select {
		case <-ctx.Done():
			return AbortError("retry backoff")
		case <-time.After(delay):
		}
	}
	return lastErr
}

// WithTimeout runs fn with a derived context that expires after d.
// d <= 0 disables the timeout.
func WithTimeout(ctx context.Context, d time.Duration, label string, fn func(context.Context) error) error {
	if d <= 0 {
		return fn(ctx)
	}
	tctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- fn(tctx) }()

	select {
	case err := <-done:
		return classifyTimeout(err, ctx, d, label)
	case <-tctx.Done():
		// Prefer the operation's own error when it already returned.
		select {
		case err := <-done:
			return classifyTimeout(err, ctx, d, label)
		default:
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return AbortError(label)
		}
		return NewError(CodeTimeout, "%s timed out after %s", label, d).WithRetryable(true)
	}
}

// classifyTimeout normalises the error an operation returns when its context
// expires. Without this an operation that returns ctx.Err() surfaces as an
// unclassified INTERNAL error and the retry/HTTP layers cannot tell a timeout
// from a genuine bug.
func classifyTimeout(err error, parent context.Context, d time.Duration, label string) error {
	if err == nil {
		return nil
	}
	if errors.Is(parent.Err(), context.Canceled) {
		return AbortError(label)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NewError(CodeTimeout, "%s timed out after %s", label, d).WithRetryable(true)
	}
	if errors.Is(err, context.Canceled) {
		return AbortError(label)
	}
	return err
}
