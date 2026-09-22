package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"fiatless/internal/routes"
)

const readinessTimeout = 3 * time.Second

type readinessCheck func(context.Context) readinessReport

func registerHealthRoutes(router *routes.Router, ready readinessCheck) {
	router.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		// Never consult a dependency: a database outage must remove traffic, not kill the container mid-withdrawal.
		writeHealthResponse(w, http.StatusOK, "ok\n")
	})

	router.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()

		report := readinessReport{Status: readinessDegraded, Checks: []readinessCheckResult{{
			Name: "readiness", Status: checkFailed, Detail: "no readiness probe is configured",
		}}}
		if ready != nil {
			report = ready(ctx)
		}
		status := http.StatusOK
		if report.Status != readinessReady {
			status = http.StatusServiceUnavailable
		}
		writeReadinessResponse(w, status, report)
	})
}

func writeReadinessResponse(w http.ResponseWriter, status int, report readinessReport) {
	body, err := json.Marshal(report)
	if err != nil {
		writeHealthResponse(w, http.StatusServiceUnavailable, "not ready\n")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func writeHealthResponse(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
