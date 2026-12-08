package core

// Result is used where returning an error would be noisy (parsers, validators).
type Result[T any] struct {
	Value T
	Err   error
	OK    bool
}

// Ok builds a successful Result.
func Ok[T any](v T) Result[T] { return Result[T]{Value: v, OK: true} }

// Err builds a failed Result.
func Err[T any](err error) Result[T] { return Result[T]{Err: err} }

// Unwrap returns the value or panics — use only after checking OK.
func (r Result[T]) Unwrap() T {
	if !r.OK {
		panic(r.Err)
	}
	return r.Value
}

// ValueOr returns the value when OK, otherwise fallback.
func (r Result[T]) ValueOr(fallback T) T {
	if !r.OK {
		return fallback
	}
	return r.Value
}
