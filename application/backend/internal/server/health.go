package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

const readinessTimeout = 3 * time.Second

type readinessCheck func(context.Context) readinessReport

// Whether a request may read each check's detail; a probe reads every check's name and status alone.
type readinessReader func(*http.Request) bool

// With no reader, no request reads a detail.
func registerHealthRoutes(router *routes.Router, ready readinessCheck, mayRead ...readinessReader) {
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
		if len(mayRead) == 0 || !mayRead[0](r) {
			for index := range report.Checks {
				report.Checks[index].Detail = ""
			}
		}
		writeReadinessResponse(w, status, report)
	})
}

// AUTH-3: the details name a halted network's treasuries, a recovery hold and the failing lanes, which the API shows an
// operator alone, so only a key with admin:metrics reads them, as it reads the metrics.
func metricsReader(verifier *apiauth.Verifier) readinessReader {
	return func(r *http.Request) bool {
		secret, ok := bearerCredential(r.Header)
		if !ok {
			return false
		}
		principal, ok := verifier.Authenticate(secret)
		return ok && principal.HasAll(apiauth.ScopeAdminMetrics)
	}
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
