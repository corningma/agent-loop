package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/corningma/agent-loop/runtime"
	"github.com/corningma/agent-loop/server"
)

type serverRunner struct {
	srv  *server.Server
	addr string
}

func (s *serverRunner) start(ctx context.Context, loop *runtime.Loop) error {
	mux := s.srv.Handler()
	httpServer := &http.Server{
		Addr:              s.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// No write timeout: SSE streams must stay open.
		IdleTimeout: 120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		loop.Logger().Info("agent-loop listening", map[string]any{
			"addr":   s.addr,
			"agents": len(loop.Config.Agents),
			"tools":  len(loop.Tools.Names()),
			"flows":  len(loop.Flows.Names()),
		})
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		loop.Logger().Info("shutting down", nil)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}
