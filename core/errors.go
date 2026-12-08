package core

import (
	"errors"
	"fmt"
	"time"
)

// Code is a stable, machine-readable error classification. Callers, guardrails
// and observability branch on Code instead of matching message strings.
type Code string

const (
	CodeConfigInvalid      Code = "CONFIG_INVALID"
	CodeValidationFailed   Code = "VALIDATION_FAILED"
	CodeProviderError      Code = "PROVIDER_ERROR"
	CodeProviderRateLimit  Code = "PROVIDER_RATE_LIMIT"
	CodeProviderTimeout    Code = "PROVIDER_TIMEOUT"
	CodeToolNotFound       Code = "TOOL_NOT_FOUND"
	CodeToolArgsInvalid    Code = "TOOL_ARGS_INVALID"
	CodeToolExecutionError Code = "TOOL_EXECUTION_FAILED"
	CodeToolDenied         Code = "TOOL_DENIED"
	CodeGuardrailBlocked   Code = "GUARDRAIL_BLOCKED"
	CodeBudgetExceeded     Code = "BUDGET_EXCEEDED"
	CodeLoopDetected       Code = "LOOP_DETECTED"
	CodeFlowInvalid        Code = "FLOW_INVALID"
	CodeFlowNodeFailed     Code = "FLOW_NODE_FAILED"
	CodeCheckpointInvalid  Code = "CHECKPOINT_INVALID"
	CodeAborted            Code = "ABORTED"
	CodeTimeout            Code = "TIMEOUT"
	CodeInternal           Code = "INTERNAL"
)

// Error is the single error type the framework raises. It carries a stable
// code, structured details safe to log, an advisory Retryable flag and an
// optional server-provided retry delay.
type Error struct {
	Code       Code
	Message    string
	Retryable  bool
	Details    map[string]any
	RetryAfter time.Duration
	cause      error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.cause)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.cause }

// NewError builds an Error.
func NewError(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Wrap attaches a cause and a code.
func Wrap(code Code, cause error, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), cause: cause}
}

// WithDetails sets the structured details map and returns the error.
func (e *Error) WithDetails(details map[string]any) *Error { e.Details = details; return e }

// WithRetryable sets the retryability flag and returns the error.
func (e *Error) WithRetryable(v bool) *Error { e.Retryable = v; return e }

// WithRetryAfter sets the suggested backoff and returns the error.
func (e *Error) WithRetryAfter(d time.Duration) *Error { e.RetryAfter = d; return e }

// Failing is the sentinel returned by From when nothing better is available.
var (
	ErrAborted = NewError(CodeAborted, "aborted")
)

// CodeOf extracts the Code from any error, defaulting to CodeInternal.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeInternal
}

// IsCode reports whether err carries the given code.
func IsCode(err error, code Code) bool { return CodeOf(err) == code }

// IsAborted reports whether err represents cancellation.
func IsAborted(err error) bool {
	if err == nil {
		return false
	}
	if IsCode(err, CodeAborted) {
		return true
	}
	return errors.Is(err, ErrAborted)
}

// From normalises any error into *Error without losing a cause chain.
func From(err error, code Code, format string, args ...any) *Error {
	if err == nil {
		return NewError(code, format, args...)
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Wrap(code, err, format, args...)
}

// AbortError builds a cancellation error.
func AbortError(what string) *Error { return NewError(CodeAborted, "%s aborted", what) }
