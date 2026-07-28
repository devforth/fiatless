package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"
)

// readinessTimeout bounds the probe. It reads four small queries; anything
// slower than this is itself the answer.
const readinessTimeout = 3 * time.Second

// readinessCheck answers with a full report rather than an error, because
// "not ready" is three different operational situations and an orchestrator,
// an operator and an alert each need to tell them apart. See readiness.go.
type readinessCheck func(context.Context) readinessReport

func registerHealthRoutes(router *mux.Router, ready readinessCheck) {
	router.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		// Liveness must never consult a dependency. A process that is running
		// but cannot reach its database needs its traffic removed, not its
		// container killed and its in-flight withdrawals abandoned.
		writeHealthResponse(w, http.StatusOK, "ok\n")
	}).Methods(http.MethodGet)

	router.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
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
	}).Methods(http.MethodGet)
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
