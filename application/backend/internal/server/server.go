package server

import (
	"context"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/applog"
)

const shutdownTimeout = 15 * time.Second

type Server struct {
	http *http.Server
}

func New(a *app.App) *Server {
	return &Server{
		http: &http.Server{
			Addr:    ":" + a.Config.Port,
			Handler: NewRouter(a),
			// No WriteTimeout: cutting a withdrawal response after its broadcast is worse than a held connection.
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    1 << 20,
		},
	}
}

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
