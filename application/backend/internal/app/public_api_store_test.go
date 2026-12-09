package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Signet's real truncated genesis (the CAIP-2 reference); Provision refuses any other value.
const signetGenesis = "00000008819873e925422c1ff0f99f7c"

func TestComposedApplicationServesItsOwnPublicAPIStore(t *testing.T) {
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	assetID := provisioning.DeriveCanonicalAssetID(networkID, "native")

	t.Run("every replica creates deposit addresses", func(t *testing.T) {
		application := composeApplication(t)

		if got := application.DepositAddresses[networkID].AddressType; got != "p2tr" {
			t.Fatalf("startup derived address type %q for signet, want p2tr: the "+
				"public API creates POST /wallets' address from exactly this source", got)
		}

		store, err := application.PublicAPIStore()
		if err != nil {
			t.Fatalf("a composed application could not build its own public API store: %v", err)
		}
		created, err := createDepositWallet(store, networkID, assetID, "composed")
		if err != nil || created.StatusCode != 201 {
			t.Fatalf("a composed deployment refused a deposit wallet for its own "+
				"provisioned network: %+v, %v", created, err)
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
	return store.CreateDepositWallet(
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
			ExternalID: testutil.NewExternalID(),
			AssetID:    assetID, Amount: testutil.MustParseExactAmount("1"),
			// A valid signet address, so a wrong one cannot pass for a capability refusal.
			DestinationAddress: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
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
		NetworkID: network, Standard: models.AssetStandardNative, DepositEnabled: true,
	}
	valid := publishingChain{network, []repositories.RuntimeAssetCapability{capability}}
	if err := composeChain(context.Background(), repos, valid); err != nil {
		t.Fatalf("a chain the store accepts was refused: %v", err)
	}

	capability.Standard = "not-a-standard"
	refused := publishingChain{network, []repositories.RuntimeAssetCapability{capability}}
	err := composeChain(context.Background(), repos, refused)
	if err == nil || !strings.Contains(err.Error(), "runtime asset capability is invalid") {
		t.Fatalf("a capability the store refuses returned %v, want the store's refusal", err)
	}
}
