// Package actions holds the trip-flow logic that MCP cannot provide.
//
// Each function is registered under a trip_ prefix so a shared process can host
// several business repos' actions without name collisions.
package actions

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
)

// bookTicketSeq makes the fake booking ids distinguishable in tests.
var bookTicketSeq int

// BookTicket books the chosen transport.
//
// In a real deployment this calls the rail/air booking API. The dry-run flag
// keeps the example runnable without credentials and makes the rebook loop
// testable offline.
func BookTicket(dryRun bool) flow.Action {
	return func(ctx *flow.Context) (any, error) {
		transport, _ := ctx.State["transport"].(string)
		if transport == "" {
			return nil, core.NewError(core.CodeToolArgsInvalid,
				"trip_book_ticket: state.transport is not set; the choose node must run first")
		}
		if !dryRun {
			return nil, core.NewError(core.CodeInternal,
				"real booking not wired; run with -dry-run")
		}
		bookTicketSeq++
		out := map[string]any{
			"transport": transport,
			"ticketId":  fmt.Sprintf("T%04d", bookTicketSeq),
		}
		// Simulate the traveller changing their mind exactly once, driven by
		// flow input so the rebook edge is exercisable.
		if want, _ := ctx.Input["wantRebook"].(bool); want {
			if again, _ := ctx.State["forceRebook"].(bool); !again {
				ctx.State["forceRebook"] = true
				out["needsRebook"] = true
			}
		}
		return out, nil
	}
}

// SendSMS notifies the traveller.
func SendSMS(dryRun bool) flow.Action {
	return func(ctx *flow.Context) (any, error) {
		if !dryRun {
			return nil, core.NewError(core.CodeInternal,
				"real SMS gateway not wired; run with -dry-run")
		}
		return map[string]any{"sent": true}, nil
	}
}

// QueryHotels returns a hotel list for the destination.
//
// In production the hotel agent would call the Meituan MCP server. Under
// -dry-run it returns a stable list so the flow — including the "re-choose
// transport" branch — is exercisable without credentials.
func QueryHotels(dryRun bool) flow.Action {
	return func(ctx *flow.Context) (any, error) {
		if !dryRun {
			return nil, core.NewError(core.CodeInternal,
				"real hotel search not wired; run with -dry-run")
		}
		dest, _ := ctx.Input["destination"].(string)
		return map[string]any{
			"hotels": []any{
				map[string]any{"value": "hotel-a", "label": "A酒店 4.8分 ¥420/晚"},
				map[string]any{"value": "hotel-b", "label": "B酒店 4.5分 ¥310/晚"},
			},
			"destination": dest,
		}, nil
	}
}

// RandomDelay simulates a slow upstream call.
//
// It draws 1..5 and sleeps that many seconds, which is what makes the viewer's
// in-flight state observable: without a delay the whole flow finishes between
// two browser frames and the choice panel barely appears.
//
// The sleep is cancelable: if the caller aborts (browser closed, request
// cancelled) the action returns immediately instead of holding the goroutine
// for the full duration.
func RandomDelay(_ bool) flow.Action {
	return func(ctx *flow.Context) (any, error) {
		seconds := rand.Intn(5) + 1

		cctx := ctx.Ctx
		if cctx == nil {
			cctx = context.Background()
		}
		timer := time.NewTimer(time.Duration(seconds) * time.Second)
		defer timer.Stop()

		select {
		case <-timer.C:
			return map[string]any{"seconds": seconds}, nil
		case <-cctx.Done():
			return nil, core.AbortError("trip_random_delay")
		}
	}
}

// Register installs every trip-flow action.
func Register(dryRun bool) {
	flow.RegisterAction("trip_book_ticket", BookTicket(dryRun))
	flow.RegisterAction("trip_send_sms", SendSMS(dryRun))
	flow.RegisterAction("trip_query_hotels", QueryHotels(dryRun))
	flow.RegisterAction("trip_random_delay", RandomDelay(dryRun))
}
