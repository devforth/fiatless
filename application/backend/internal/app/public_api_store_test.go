package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/app/chains"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// Signet's real truncated genesis (the CAIP-2 reference); Provision refuses any other value.
const signetGenesis = "00000008819873e925422c1ff0f99f7c"

func TestComposedApplicationServesItsOwnPublicAPIStore(t *testing.T) {
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	assetID := provisioning.DeriveCanonicalAssetID(networkID, "native")

	t.Run("a replica running the allocation worker admits deposits", func(t *testing.T) {
		application := composeApplication(t)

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

		// No BITCOIN_OUTBOUND_ENABLED, so withdrawals must be refused; otherwise an admit-everything store passes.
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

	t.Run("an API-only replica advertises no deposit", func(t *testing.T) {
		t.Setenv("DEPOSIT_WALLET_WORKER_ENABLED", "false")
		application := composeApplication(t)

		if application.DepositWalletAllocationTask != nil {
			t.Fatal("DEPOSIT_WALLET_WORKER_ENABLED=false still composed an allocation task")
		}
		// The map survives the switch by design, so the refusal below can only come from the nil task.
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
		context.Background(), storeClaim("deposit-"+label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: "public-api-store-" + label,
			AssetIDs: []uuid.UUID{assetID}, RequestedBy: "public-api-store-test",
		})
}

func createWithdrawal(
	store *repositories.SQLExternalAPIStore, assetID uuid.UUID, label string,
) error {
	_, err := store.CreateQueuedWithdrawal(
		context.Background(), storeClaim("withdrawal-"+label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			// A valid signet address, so a wrong one cannot pass for a capability refusal.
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

type publishingChain struct {
	network      uuid.UUID
	capabilities []repositories.RuntimeAssetCapability
}

func (c publishingChain) Name() string                       { return "publishing" }
func (c publishingChain) Config() any                        { return &struct{}{} }
func (c publishingChain) ApplyProcessMode(config.Mode) error { return nil }
func (c publishingChain) BlockchainIDs() []uuid.UUID         { return []uuid.UUID{c.network} }
func (c publishingChain) Init(chains.Deps) (bool, error)     { return true, nil }
func (c publishingChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	return c.capabilities
}

func TestAChainTheAPIStoreRefusesFailsItsOwnComposition(t *testing.T) {
	repos := repositories.NewRepositories(testutil.NewPostgresDB(t))
	network := uuid.New()
	capability := repositories.RuntimeAssetCapability{
		NetworkID: network, Standard: models.AssetStandardNative,
		AllowlistRevision: 1, DepositEnabled: true,
	}
	valid := publishingChain{network, []repositories.RuntimeAssetCapability{capability}}
	if err := composeChain(context.Background(), repos, valid); err != nil {
		t.Fatalf("a chain the store accepts was refused: %v", err)
	}

	capability.AllowlistRevision = 0
	refused := publishingChain{network, []repositories.RuntimeAssetCapability{capability}}
	err := composeChain(context.Background(), repos, refused)
	if err == nil || !strings.Contains(err.Error(), "names no pinned allowlist revision") {
		t.Fatalf("a capability the store refuses returned %v, want the store's refusal", err)
	}
}
