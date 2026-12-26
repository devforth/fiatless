package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// /readyz is unauthenticated: a refusal keeps its own words and loses what it quotes of a URL, of user info or of the
// database driver. The log line that recorded the failure keeps the whole text.
func TestReadinessWithholdsTheDriverTextAndURLsARefusalQuotes(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	_, scheduler := readinessFixture(t, runtimeDB)

	// The driver's and the transport's own errors, as composition wraps them (sweep_policy_store.go wraps with %w).
	statement := runtimeDB.Exec(`SELECT * FROM chain_sweep_policies_renamed`).Error
	if _, ok := errors.AsType[*pgconn.PgError](statement); !ok {
		t.Fatalf("the statement failed with %v, not the driver's error", statement)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, connect := pgconn.Connect(ctx,
		"postgres://fiatless_runtime_user:db-password-secret@127.0.0.1:1/fiatless_db_name?sslmode=disable")
	if connect == nil || !strings.Contains(connect.Error(), "fiatless_runtime_user") {
		t.Fatalf("the connection error %v does not carry the user, so this test proves nothing", connect)
	}
	response, node := http.Get("http://127.0.0.1:1/v3/provider-key-secret?apikey=query-secret")
	if response != nil {
		_ = response.Body.Close()
	}
	if node == nil || !strings.Contains(node.Error(), "provider-key-secret") {
		t.Fatalf("the node error %v does not carry its URL, so this test proves nothing", node)
	}

	router := routes.NewRouter()
	registerHealthRoutes(router, newReadinessProbe(&app.App{
		Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
		Chains: []chains.Chain{stubChain{skips: []string{`network eip155:1: compose sweep views: ` +
			`Post "https://node.example/v2/skip-key-secret": dial tcp: lookup node.example: no such host`}}},
		ChainFailures: []app.ChainFailure{
			{Chain: "EVM (Ethereum/BSC)", Err: fmt.Errorf("compose canonical EVM sweep worker: %w",
				fmt.Errorf("load sweep policies: %w", statement))},
			{Chain: "Bitcoin", Err: fmt.Errorf("initialize: initialize bitcoin wallet manager: %w", connect)},
			{Chain: "Solana", Err: fmt.Errorf("provision: read the node's genesis hash: %w", node)},
			{Chain: "Tron", Err: errors.New(`initialize: mainnet Tron endpoint "tron-user:tron-pass@grpc.example.com:50051" ` +
				`requires TRON_NODE_TLS=true: signed transactions would otherwise be broadcast over plaintext gRPC`)},
		},
	}), readsDetails)

	body := reportBody(t, router)
	for _, secret := range []string{
		"chain_sweep_policies_renamed", "does not exist", "fiatless_runtime_user", "fiatless_db_name",
		"db-password-secret", "provider-key-secret", "query-secret", "skip-key-secret", "tron-user", "tron-pass",
	} {
		if strings.Contains(body, secret) {
			t.Errorf("the unauthenticated /readyz body says %q: %s", secret, body)
		}
	}
	report, code := getReadiness(t, router)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503 while chains are left out", code)
	}
	// What the refusal itself says stays, so the operator still knows the cause, the step and where to look.
	chainsDetail, lanes := checkDetail(report, "chains"), checkDetail(report, "money_lanes")
	for _, want := range []string{
		"EVM (Ethereum/BSC): compose canonical EVM sweep worker: load sweep policies: database error 42P01",
		"Bitcoin: initialize: initialize bitcoin wallet manager: ", "Solana: provision: read the node's genesis hash: ",
		"Tron: initialize: mainnet Tron endpoint ", "grpc.example.com:50051", "requires TRON_NODE_TLS=true", "the api log",
	} {
		if !strings.Contains(chainsDetail, want) {
			t.Errorf("the chains check %q no longer says %q", chainsDetail, want)
		}
	}
	if !strings.Contains(lanes, "network eip155:1: compose sweep views: ") {
		t.Errorf("money_lanes %q no longer names the skipped network", lanes)
	}
}
