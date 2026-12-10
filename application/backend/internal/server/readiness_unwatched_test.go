package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const unwatchedSentence = "scanned before but not run here, so their deposits are not being watched -- "

// A network the database holds a scanner checkpoint for, that this process neither runs nor left out, is named.
func TestReadinessNamesANetworkTheDatabaseScannedThatNothingHereWatches(t *testing.T) {
	t.Run("a process that composed no chain over scanned networks is degraded and pages", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		first, second := seedScannedNetwork(t, ownerDB, "Restored one"), seedScannedNetwork(t, ownerDB, "Restored two")
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, scheduler := readinessFixture(t, runtimeDB)

		want := fmt.Sprintf("failed: %sRestored one TESTNET (%s), Restored two TESTNET (%s); configure each and "+
			"recreate the api with the new environment, or retire it -- see "+
			"https://devforth.github.io/fiatless/operate/install/deploy#a-network-nothing-runs",
			unwatchedSentence, first, second)
		detail := requireOnlyChainsFailed(t, router)
		if detail != want {
			t.Fatalf("chains check = %q, want %q", detail, want)
		}
		assertRunbookResolves(t, "the chains check", regexp.MustCompile(regexp.QuoteMeta(docsSiteURL)+`\S+`).FindString(detail))
		// ReplicaNotReady reads this gauge.
		probe := newReadinessProbe(&app.App{Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler})
		requireGauge(t, renderAsRuntime(t, ownerDB, probe), "fiatless_ready", 0, 0)
	})

	t.Run("a network dropped from the configuration is named, the one it runs is not", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		composed, dropped := seedScannedNetwork(t, ownerDB, "Composed"), seedScannedNetwork(t, ownerDB, "Dropped")
		router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB), composed)

		detail := requireOnlyChainsFailed(t, router)
		if !strings.Contains(detail, unwatchedSentence+"Dropped TESTNET ("+dropped.String()+");") ||
			strings.Contains(detail, composed.String()) {
			t.Fatalf("chains check = %q, want only %s named", detail, dropped)
		}
	})

	t.Run("a network left out is reported as before", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		composed, leftOut := seedScannedNetwork(t, ownerDB, "Composed"), seedScannedNetwork(t, ownerDB, "Left out")
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		_, scheduler := readinessFixture(t, runtimeDB)
		router := routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(&app.App{
			Repositories: repositories.NewRepositories(runtimeDB), Scheduler: scheduler,
			Chains: []chains.Chain{stubChain{networks: []uuid.UUID{composed}}},
			ChainFailures: []app.ChainFailure{{
				Chain: "Left out", Err: errors.New("its node serves another network"), Networks: []uuid.UUID{leftOut},
			}},
		}), readsDetails)

		const want = "failed: configured but not composed, so nothing is watching them -- " +
			"Left out: its node serves another network"
		if detail := requireOnlyChainsFailed(t, router); detail != want {
			t.Fatalf("chains check = %q, want %q", detail, want)
		}
	})

	t.Run("a network nothing has scanned is not named", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		seedNetwork(t, ownerDB, "Never scanned", "TESTNET", uuid.New())
		router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB))
		requireReady(t, router)
	})

	t.Run("a dynamic EVM network pending restart is named only once it has a checkpoint", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		// The console stages it under ids derived from its chain id; the restart provisions it.
		staged := seedNetwork(t, ownerDB, "evm-80009", "EVM", constants.DeriveBlockchainID("evm-80009"))
		router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB))
		requireReady(t, router)

		seedCheckpoint(t, ownerDB, staged)
		if detail := requireOnlyChainsFailed(t, router); !strings.Contains(detail, "evm-80009 EVM ("+staged.String()+")") {
			t.Fatalf("chains check = %q, want the provisioned network named", detail)
		}
	})

	t.Run("a retired network is not named", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		retired := seedScannedNetwork(t, ownerDB, "Retired")
		mustSeed(t, ownerDB, `UPDATE chains SET is_active = false
			WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, retired)
		router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB))
		requireReady(t, router)
	})
}

func requireOnlyChainsFailed(t *testing.T, router *routes.Router) string {
	t.Helper()
	report, code := getReadiness(t, router)
	if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
		t.Fatalf("readiness = %d %+v, want 503 degraded", code, report)
	}
	for _, check := range report.Checks {
		if check.Status == checkFailed && check.Name != "chains" {
			t.Fatalf("check %s failed too (%s): the chains check is not what degrades", check.Name, check.Detail)
		}
	}
	return checkDetail(report, "chains")
}

func requireReady(t *testing.T, router *routes.Router) {
	t.Helper()
	if report, code := getReadiness(t, router); code != http.StatusOK || report.Status != readinessReady {
		t.Fatalf("readiness = %d %+v, want 200 ready", code, report)
	}
}

// A network under its own active family, as seeding or the console stages one; nothing has scanned it.
func seedNetwork(t *testing.T, db *gorm.DB, name, network string, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	coinID, chainID := uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustSeed(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, 'TST')`,
		coinID, "coin-"+suffix, name)
	mustSeed(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, ?, 'TST', ?, true)`, chainID, "chain-"+suffix, name, coinID)
	mustSeed(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, ?, 'TST', ?)`,
		blockchainID, chainID, name, network)
	return blockchainID
}

// What a scanner's first start leaves: the network's canonical rows and its stream's checkpoint.
func seedCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "test", Reference: blockchainID.String()[:8],
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "readiness test", VerificationSource: "test",
	}}, "readiness-test"); err != nil {
		t.Fatalf("provision %s: %v", blockchainID, err)
	}
	mustSeed(t, db, `INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, allowlist_revision, next_position)
		VALUES (?, ?, 'live:test:v1', 1, 0)`, uuid.New(), blockchainID)
}

func seedScannedNetwork(t *testing.T, db *gorm.DB, name string) uuid.UUID {
	t.Helper()
	blockchainID := seedNetwork(t, db, name, "TESTNET", uuid.New())
	seedCheckpoint(t, db, blockchainID)
	return blockchainID
}
