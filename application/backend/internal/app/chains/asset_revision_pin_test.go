package chains

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Real env -> Init -> Provision; a second call on the same database is a restart.
func provisionedXRPLChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) *xrplChain {
	t.Helper()
	chain := &xrplChain{}
	loadXRPLChain(t, chain, db, nodeURL, overrides, config.ModeTestnet)
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision testnet XRPL: %v", err)
	}
	return chain
}

// Stops before Provision, so a caller can stage rows, such as a reviewed custody binding, in between.
func loadXRPLChain(
	t *testing.T, chain *xrplChain, db *gorm.DB, nodeURL string,
	overrides map[string]string, mode config.Mode,
) {
	t.Helper()
	environment := map[string]string{
		"XRPL_WALLET_MNEMONIC":  xrplSweepProvisionMnemonic,
		"XRPL_NODE_URL":         nodeURL,
		"XRPL_OUTBOUND_ENABLED": "true",
	}
	maps.Copy(environment, overrides)
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
	}); err != nil {
		t.Fatalf("process XRPL configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: mode,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the XRPL chain: enabled=%v err=%v", enabled, err)
	}
}

func storeFor(t *testing.T, db *gorm.DB, chain Chain) *repositories.SQLExternalAPIStore {
	t.Helper()
	capabilities, err := CollectPublicAssetCapabilities([]Chain{chain})
	if err != nil {
		t.Fatalf("collect capabilities: %v", err)
	}
	sources, err := CollectDepositAddressSources([]Chain{chain})
	if err != nil {
		t.Fatalf("collect the deposit address sources: %v", err)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, EnabledBlockchainIDs([]Chain{chain}), sources, capabilities)
	if err != nil {
		t.Fatalf("construct the external API store: %v", err)
	}
	return store
}

func capabilityFor(
	t *testing.T, chain PublicAssetCapabilityProvider, standard models.AssetStandard,
) repositories.RuntimeAssetCapability {
	t.Helper()
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard == standard {
			return capability
		}
	}
	t.Fatalf("the chain published no %s capability", standard)
	return repositories.RuntimeAssetCapability{}
}

// One wallet in its own transaction, as POST /wallets creates one in its own.
func createWallet[W any](
	ctx context.Context, db *gorm.DB, create func(context.Context, *gorm.DB, uuid.UUID) (W, error), id uuid.UUID,
) (W, error) {
	var created W
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		created, err = create(ctx, tx, id)
		return err
	})
	return created, err
}

func nativeAssetID(networkID uuid.UUID) uuid.UUID {
	return provisioning.DeriveCanonicalAssetID(networkID, "native")
}

func createDepositWallet(
	store *repositories.SQLExternalAPIStore,
	networkID uuid.UUID, label string,
) error {
	_, err := store.CreateDepositWallet(
		context.Background(), repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: label,
			RequestedBy: "revision-pin-test",
		})
	return err
}

const splListingMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

const revisionPinPayee = "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"

func revisionPinToken() listedToken {
	return listedToken{
		name: "Solana USDC", networkID: chainids.GetSolanaBlockchainID(models.SolanaDevnet),
		standard: models.AssetStandardSolanaSPL, contract: splListingMint, coin: "usdc", decimals: 6,
		tokenProgram: string(assets.SolanaOriginalTokenProgram),
	}
}

// A token listed on a running deployment is paid by that process and by the next one.
func TestAListedTokenIsPaidBeforeAndAfterARestart(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := solanaCompositionNode(t)
	token := revisionPinToken()
	var listed uuid.UUID
	for _, process := range []string{"running", "restarted"} {
		chain, err := provisionSolanaChain(t, db, node, map[string]string{"SOLANA_OUTBOUND_ENABLED": "true"})
		if err != nil {
			t.Fatalf("provision the %s Solana: %v", process, err)
		}
		store := storeFor(t, db, chain)
		if listed == uuid.Nil {
			listed = listWhileRunning(t, db, token)
		}
		if err := createListedPayout(store, listed, revisionPinPayee); err != nil {
			t.Fatalf("the %s process refused a payout of the listed token: %v", process, err)
		}
		if err := createDepositWallet(store, token.networkID, "revision-pin-"+process); err != nil {
			t.Fatalf("the %s process refused a deposit address: %v", process, err)
		}
	}
}

// Staged deterministically: the admission fires on startup's first node call, inside Provision.
func TestAnAdmissionDuringStartupLetsTheStartupFinish(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	token := revisionPinToken()
	networkID := token.networkID
	nodeURL := solanaCompositionNode(t)

	// Admission needs a revision to supersede, so the race needs a deployment that already ran once.
	if _, err := provisionSolanaChain(t, db, nodeURL, nil); err != nil {
		t.Fatalf("provision Solana once: %v", err)
	}

	target, err := url.Parse(nodeURL)
	if err != nil {
		t.Fatalf("parse the fake node URL: %v", err)
	}
	node := httputil.NewSingleHostReverseProxy(target)
	var (
		once     sync.Once
		mutex    sync.Mutex
		admitErr error
		admitted provisioning.AdmissionResult
		// Armed after Init, so the wallet manager's node traffic cannot fire the admission early.
		armed = make(chan struct{})
	)
	racing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-armed:
			once.Do(func() {
				mutex.Lock()
				defer mutex.Unlock()
				// No testing.T here: this is an HTTP handler's goroutine.
				admitted, admitErr = ops.AdmitAsset(context.Background(), db, ops.AdmitAssetRequest{
					BlockchainID: networkID, Standard: token.standard, Contract: token.contract,
					TokenProgram: token.tokenProgram, Decimals: token.decimals,
					Describer: testutil.TokenContract{Decimals: token.decimals}, Coin: token.coin,
					Operator: "revision-pin-test", Reason: "listed during a startup",
				})
			})
		default:
		}
		node.ServeHTTP(w, r)
	}))
	t.Cleanup(racing.Close)

	chain := loadSolanaChain(t, db, racing.URL, nil, config.ModeTestnet)
	close(armed)

	provisionErr := chain.Provision(context.Background())
	mutex.Lock()
	defer mutex.Unlock()
	if admitErr != nil {
		t.Fatalf("the raced admission itself failed, so no race was staged: %v", admitErr)
	}
	if admitted.Revision != 2 {
		t.Fatalf("the raced admission published revision %d, want 2, so no race was staged", admitted.Revision)
	}
	if provisionErr != nil {
		t.Fatalf("an admission during startup refused the startup: %v", provisionErr)
	}
	var checkpoint int64
	if err := db.Raw(`SELECT allowlist_revision FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		networkID).Scan(&checkpoint).Error; err != nil || checkpoint != 2 {
		t.Fatalf("the checkpoint after the raced startup is at revision %d (%v), want the admitted 2", checkpoint, err)
	}
	if err := createDepositWallet(storeFor(t, db, chain), networkID,
		"startup-race-"+uuid.NewString()); err != nil {
		t.Fatalf("the started deployment refused a native deposit: %v", err)
	}
}
