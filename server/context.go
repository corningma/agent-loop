package server

import (
	"context"
	"net/http"
)

// contextFromRequest returns a context that is cancelled when the client
// disconnects, so an abandoned request stops the run instead of burning tokens.
func contextFromRequest(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	return ctx, cancel
}
