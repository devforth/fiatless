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
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A refused pass entry is named by its position: quoted, the user-info rule read its transaction id as user info, and
// a key pasted there by mistake reached this unauthenticated body.
func TestReadinessNamesARefusedPassEntryByItsPositionAndQuotesNone(t *testing.T) {
	const (
		tx   = "9c78f385a8e3d6e80624089a3e57851f3db6fde3b587e810a4e7842a0f70a140"
		hash = "0000000004515fa042ddbc45e4a8ab7950cd7f34f9f36010db9acd50135121bb"
		key  = "5f1e0a9c3b7d2e4f6a8c0b1d3e5f7a9c2b4d6e8f0a1c3e5b7d9f1a3c5e7b9d0f"
	)
	_, tronErr := chaintron.ParsePassUnreadable(tx + "@" + hash + ", " + tx + "@" + hash[:62])
	_, solanaErr := chainsolana.ParsePassUnreadable(key)
	if tronErr == nil || solanaErr == nil {
		t.Fatalf("the entries were taken: %v, %v", tronErr, solanaErr)
	}
	for text, want := range map[string]string{
		publicText(fmt.Sprint(fmt.Errorf("compose canonical Tron runtime: TRON_CANONICAL_PASS_UNREADABLE: %w",
			tronErr))): "TRON_CANONICAL_PASS_UNREADABLE: entry 2 is not <transaction id>@<block hash>",
		publicText(fmt.Sprint(fmt.Errorf("SOLANA_CANONICAL_PASS_UNREADABLE: %w", solanaErr))): "SOLANA_CANONICAL_" +
			"PASS_UNREADABLE: entry 1 is not <signature>@<block hash>",
	} {
		if !strings.Contains(text, want) || !strings.Contains(text, "recreate the api with the new environment") ||
			strings.Contains(text, "<user info") || strings.Contains(text, tx) || strings.Contains(text, key) ||
			strings.Contains(text, hash[:62]) {
			t.Errorf("/readyz says %q, want %q and the next step, quoting nothing of the entry", text, want)
		}
	}
}

// /readyz is unauthenticated: a refusal keeps its own words and loses what it quotes of a URL, of user info or of the
// database driver. The log line that recorded the failure keeps the whole text.
func TestReadinessWithholdsTheDriverTextAndURLsARefusalQuotes(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	_, scheduler := readinessFixture(t, runtimeDB)

	// The driver's and the transport's own errors, as composition wraps them (sweep_policy_store.go wraps with %w).
	statement := runtimeDB.Exec(`SELECT * FROM chain_sweep_policies_renamed`).Error
	var refused *pgconn.PgError
	if !errors.As(statement, &refused) {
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
