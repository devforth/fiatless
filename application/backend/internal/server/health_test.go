package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

// The readiness tests read each check's detail, as an operator's admin:metrics key does.
var readsDetails readinessReader = func(*http.Request) bool { return true }

// AUTH-3: a probe, or a key without admin:metrics, reads each check's name and status alone; the detail, which can name
// a halted network's treasuries and a recovery hold, goes only to a key with admin:metrics.
func TestReadinessDetailIsForAnAdminMetricsKeyAlone(t *testing.T) {
	keys := ""
	secrets := map[string]string{}
	for _, key := range []struct{ id, scope string }{{"metrics", "admin:metrics"}, {"ledger", "ledger:read"}} {
		secret := "readiness-" + key.id + "-key"
		secrets[key.id] = secret
		digest := sha256.Sum256([]byte(secret))
		keys += fmt.Sprintf(`,{"id":%q,"sha256":%q,"scopes":[%q]}`, key.id, hex.EncodeToString(digest[:]), key.scope)
	}
	verifier, err := apiauth.NewVerifier("[" + keys[1:] + "]")
	if err != nil {
		t.Fatal(err)
	}
	router := routes.NewRouter()
	registerHealthRoutes(router, func(context.Context) readinessReport {
		return readinessReport{Status: readinessDegraded, Checks: []readinessCheckResult{
			{Name: "money_lanes", Status: checkOK, Detail: "network n is bound to treasury TBound"},
			{Name: "chains", Status: checkFailed, Detail: "configured but not composed"},
		}}
	}, metricsReader(verifier))
	for name, authorization := range map[string]string{
		"a probe": "", "a ledger key": "Bearer " + secrets["ledger"], "a wrong key": "Bearer readiness-guess",
		"an admin:metrics key": "Bearer " + secrets["metrics"],
	} {
		request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		report := decodeReadiness(t, response)
		if response.Code != http.StatusServiceUnavailable || report.Status != readinessDegraded ||
			len(report.Checks) != 2 || report.Checks[1].Name != "chains" || report.Checks[1].Status != checkFailed {
			t.Fatalf("%s reads %d %+v, want every check's name and status", name, response.Code, report)
		}
		detailed := strings.Contains(response.Body.String(), "TBound")
		if detailed != (name == "an admin:metrics key") {
			t.Fatalf("%s reads the details %t: %s", name, detailed, response.Body.String())
		}
	}
}

func decodeReadiness(t *testing.T, response *httptest.ResponseRecorder) readinessReport {
	t.Helper()
	var report readinessReport
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode readiness body %q: %v", response.Body.String(), err)
	}
	return report
}

func TestHealthRoutes(t *testing.T) {
	var readinessCalls int
	router := routes.NewRouter()
	registerHealthRoutes(router, func(context.Context) readinessReport {
		readinessCalls++
		return readinessReport{Status: readinessReady, Checks: []readinessCheckResult{
			{Name: "database", Status: checkOK},
		}}
	}, readsDetails)

	live := httptest.NewRecorder()
	router.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if live.Code != http.StatusOK || live.Body.String() != "ok\n" {
		t.Fatalf("live response = %d %q", live.Code, live.Body.String())
	}
	if readinessCalls != 0 {
		t.Fatal("liveness consulted readiness dependencies")
	}

	ready := httptest.NewRecorder()
	router.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("ready response = %d %q", ready.Code, ready.Body.String())
	}
	if got := decodeReadiness(t, ready).Status; got != readinessReady {
		t.Fatalf("readiness status = %q, want %q", got, readinessReady)
	}
	if readinessCalls != 1 {
		t.Fatalf("readiness calls = %d, want 1", readinessCalls)
	}
	for name, response := range map[string]*httptest.ResponseRecorder{
		"live":  live,
		"ready": ready,
	} {
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s Cache-Control = %q", name, response.Header().Get("Cache-Control"))
		}
	}
}

func TestReadinessDistinguishesStartingFromDegraded(t *testing.T) {
	tests := []struct {
		name       string
		check      readinessCheck
		wantStatus string
		wantDetail string
	}{
		{
			name:       "missing probe fails closed",
			wantStatus: readinessDegraded,
			wantDetail: "no readiness probe is configured",
		},
		{
			name: "a lane that has never run is starting",
			check: func(context.Context) readinessReport {
				report := readinessReport{Checks: []readinessCheckResult{
					{Name: "database", Status: checkOK},
					{Name: "tasks", Status: checkStarting, Detail: "BitcoinBlocks has not completed a first cycle"},
				}}
				report.Status = report.aggregate()
				return report
			},
			wantStatus: readinessStarting,
			wantDetail: "has not completed a first cycle",
		},
		{
			name: "a lane that stopped is degraded",
			check: func(context.Context) readinessReport {
				report := readinessReport{Checks: []readinessCheckResult{
					{Name: "database", Status: checkOK},
					{Name: "tasks", Status: checkFailed, Detail: "BitcoinBlocks last heartbeat 900s ago"},
				}}
				report.Status = report.aggregate()
				return report
			},
			wantStatus: readinessDegraded,
			wantDetail: "last heartbeat 900s ago",
		},
		{
			name: "degraded outranks starting",
			check: func(context.Context) readinessReport {
				report := readinessReport{Checks: []readinessCheckResult{
					{Name: "tasks", Status: checkStarting, Detail: "one lane warming up"},
					{Name: "schema", Status: checkFailed, Detail: "migration stream is dirty"},
				}}
				report.Status = report.aggregate()
				return report
			},
			wantStatus: readinessDegraded,
			wantDetail: "migration stream is dirty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := routes.NewRouter()
			registerHealthRoutes(router, test.check, readsDetails)
			response := httptest.NewRecorder()

			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("response code = %d, want 503; body %q", response.Code, response.Body.String())
			}
			report := decodeReadiness(t, response)
			if report.Status != test.wantStatus {
				t.Fatalf("status = %q, want %q", report.Status, test.wantStatus)
			}
			if !strings.Contains(response.Body.String(), test.wantDetail) {
				t.Fatalf("body %q does not name the deciding check %q",
					response.Body.String(), test.wantDetail)
			}
		})
	}
}
