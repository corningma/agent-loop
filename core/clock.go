package core

import "time"

// Clock is injectable so tests and evals are deterministic.
type Clock interface {
	Now() time.Time
}

// SystemClock is the production clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

// FixedClock returns a clock that advances by Step on each read.
type FixedClock struct {
	t    time.Time
	Step time.Duration
}

// NewFixedClock starts at start and advances Step per Now call.
func NewFixedClock(start time.Time, step time.Duration) *FixedClock {
	return &FixedClock{t: start, Step: step}
}

func (c *FixedClock) Now() time.Time {
	now := c.t
	c.t = c.t.Add(c.Step)
	return now
}

func nowNano() int64 { return time.Now().UnixNano() }
