package builtin

import (
	"context"
	"time"

	"github.com/corningma/agent-loop/tool"
)

// contextWithTimeout derives a deadline from the tool context.
func contextWithTimeout(ctx *tool.Context, d time.Duration) (context.Context, context.CancelFunc) {
	base := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		base = ctx.Ctx
	}
	if d <= 0 {
		return context.WithCancel(base)
	}
	return context.WithTimeout(base, d)
}
