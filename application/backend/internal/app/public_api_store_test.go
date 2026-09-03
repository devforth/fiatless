package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// storeProjectID is the default project migration 8 seeds. Every public API
// command is project-scoped, and the store refuses an unknown project before it
// reaches any capability — which would pass an "it was refused" assertion while
// proving nothing.
var storeProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// signetGenesis is Bitcoin signet's real truncated genesis hash, which is what a
// testnet deployment's CAIP-2 reference is. Provision refuses any other value,
// so this is what makes the composition below reach the public API at all.
const signetGenesis = "00000008819873e925422c1ff0f99f7c"

// TestComposedApplicationServesItsOwnPublicAPIStore closes the last seam between
// the public asset admission matrix and a running deployment.
//
// internal/app/chains's matrix proves every family's capabilities through real
// envconfig -> Init -> Provision composition, but it cannot import this package
// (this package imports it), so it passes depositWorkerReady as a parameter and
// derives the address types from chains.DepositWalletAllocatorRegistry. This
// test is the other half: a REAL App from app.New, whose
// DepositWalletAllocationTask and DepositWalletAddressTypes were produced by
// startup rather than by a caller, handed to the exact constructor
// server.NewRouter calls, with both money commands driven through the result.
//
// Without it, `a.DepositWalletAllocationTask != nil` — the expression that
// decides whether this replica advertises deposits at all — was evaluated
// nowhere in any test.
func TestComposedApplicationServesItsOwnPublicAPIStore(t *testing.T) {
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	assetID := provisioning.DeriveCanonicalAssetID(networkID, "native")

	t.Run("a replica running the allocation worker admits deposits", func(t *testing.T) {
		application := composeApplication(t)

		// The two App fields the store reads, asserted before the store is built
		// so a nil task or an empty map is reported as what it is rather than as
		// a refused command three calls later.
		if application.DepositWalletAllocationTask == nil {
			t.Fatal("startup composed no deposit-wallet allocation task, so this " +
				"replica advertises no deposit on any network and the admission " +
				"below would prove the opposite of what it claims")
		}
		if got := application.DepositWalletAddressTypes[networkID]; got != "p2tr" {
			t.Fatalf("startup derived address type %q for signet, want p2tr: the "+
				"public API admits POST /wallets against exactly this map", got)
		}

		store, err := application.PublicAPIStore()
		if err != nil {
			t.Fatalf("a composed application could not build its own public API store: %v", err)
		}
		if _, err := createDepositWallet(store, networkID, assetID, "composed"); err != nil {
			t.Fatalf("a composed deployment refused a deposit wallet for its own "+
				"provisioned network: %v", err)
		}

		// The other direction, on the same store: this deployment sets no
		// BITCOIN_OUTBOUND_ENABLED, so the withdrawal lane is not composed and the
		// capability must say so. Without this the deposit admission above would
		// also pass on a store that admits everything.
		err = createWithdrawal(store, assetID, "composed")
		if err == nil {
			t.Fatal("a deployment with no composed Bitcoin withdrawal lane accepted " +
				"a withdrawal; nothing here would ever broadcast it")
		}
		if !errors.Is(err, repositories.ErrAssetUnavailable) ||
			!strings.Contains(err.Error(), "runtime") {
			t.Fatalf("the withdrawal was refused by %v, not by the runtime capability", err)
		}
	})

	// The same deployment, same chain, same provisioned network — with the
	// allocation worker turned off, which is an ordinary API-host/worker-host
	// split rather than a broken configuration.
	t.Run("an API-only replica advertises no deposit", func(t *testing.T) {
		t.Setenv("DEPOSIT_WALLET_WORKER_ENABLED", "false")
		application := composeApplication(t)

		if application.DepositWalletAllocationTask != nil {
			t.Fatal("DEPOSIT_WALLET_WORKER_ENABLED=false still composed an allocation task")
		}
		// The capability MAP survives the switch by design — an API-only replica
		// must still be able to enqueue work for a worker replica — so the
		// refusal below has to come from the task being nil and nothing else.
		if got := application.DepositWalletAddressTypes[networkID]; got != "p2tr" {
			t.Fatalf("the disabled worker also dropped the address type map: %q", got)
		}

		store, err := application.PublicAPIStore()
		if err != nil {
			t.Fatalf("build the public API store: %v", err)
		}
		_, err = createDepositWallet(store, networkID, assetID, "api-only")
		if err == nil {
			t.Fatal("a replica with no allocation worker admitted a deposit wallet; " +
				"nothing here would ever derive the address")
		}
		if !errors.Is(err, repositories.ErrAssetUnavailable) ||
			!strings.Contains(err.Error(), "runtime") {
			t.Fatalf("the deposit wallet was refused by %v, not by the runtime capability", err)
		}
	})
}

// composeApplication runs the deployment's own startup: the environment
// composition_root_test.go already establishes, config.LoadConfig, and app.New.
func composeApplication(t *testing.T) *App {
	t.Helper()
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("compose the application: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	return application
}

func createDepositWallet(
	store *repositories.SQLExternalAPIStore, networkID, assetID uuid.UUID, label string,
) (repositories.StoredCommandResponse, error) {
	return store.CreateQueuedDepositWallet(
		context.Background(), storeProjectID, storeClaim("deposit-"+label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: "public-api-store-" + label,
			AssetIDs: []uuid.UUID{assetID}, RequestedBy: "public-api-store-test",
		})
}

func createWithdrawal(
	store *repositories.SQLExternalAPIStore, assetID uuid.UUID, label string,
) error {
	_, err := store.CreateQueuedWithdrawal(
		context.Background(), storeProjectID, storeClaim("withdrawal-"+label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			// A valid signet address, so a wrong one cannot masquerade as a
			// capability refusal.
			DestinationAddress: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "public-api-store-test",
		})
	return err
}

func storeClaim(label string) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key: label, Operation: "POST /api/v1/test",
		RequestHash: sha256.Sum256([]byte(label)),
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
}
