// Package server owns the HTTP transport layer: building the router from the
// wired-up application and running the server with graceful shutdown.
package server

import (
	"context"
	"net/http"
	"time"

	"fiatless/internal/app"
	"fiatless/internal/applog"
)

// shutdownTimeout bounds how long in-flight requests have to drain once a
// shutdown is requested.
const shutdownTimeout = 15 * time.Second

// Server wraps the HTTP server wired against the application's routes.
type Server struct {
	http *http.Server
}

// New builds an HTTP server listening on the configured port, serving the
// application's router.
func New(a *app.App) *Server {
	return &Server{
		http: &http.Server{
			Addr:    ":" + a.Config.Port,
			Handler: NewRouter(a),
			// WriteTimeout is left unset: a withdrawal makes several sequential
			// RPC round-trips, and cutting the response after a broadcast is
			// worse than a held connection. Body size is bounded by limitBody.
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    1 << 20,
		},
	}
}

// Run serves until ctx is cancelled or the server fails to start, then drains
// in-flight requests; a clean shutdown returns nil.
func (s *Server) Run(ctx context.Context) error {
	serveErr := make(chan error, 1)
	go func() {
		applog.L().Info("server started", "addr", s.http.Addr)
		if err := s.http.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		applog.L().Info("shutdown signal received, draining connections")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return s.http.Shutdown(shutdownCtx)
}
