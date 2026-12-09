package chains

import (
	"context"
	"fmt"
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
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	xrplassets "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const revisionPinIssuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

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
	for name, value := range overrides {
		environment[name] = value
	}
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

func admitIssuedCurrency(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, currency string,
) provisioning.AdmissionResult {
	t.Helper()
	admitted, err := admitIssuedCurrencyErr(db, networkID, currency)
	if err != nil {
		t.Fatalf("admit the issued currency: %v", err)
	}
	return admitted
}

// No testing.T: it runs on an HTTP handler goroutine, where t.Fatalf is unreliable.
func admitIssuedCurrencyErr(
	db *gorm.DB, networkID uuid.UUID, currency string,
) (provisioning.AdmissionResult, error) {
	if err := db.Exec(`
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization,
			approved_by, reason, created_at
		) VALUES (?, ?, false, 'revision-pin-test', 'fixture', now())
		ON CONFLICT DO NOTHING
	`, networkID, revisionPinIssuer).Error; err != nil {
		return provisioning.AdmissionResult{}, fmt.Errorf("approve the XRPL issuer: %w", err)
	}
	var coinID uuid.UUID
	if err := db.Raw(`
		SELECT chain.native_coin_id FROM chains AS chain
		  JOIN blockchains AS blockchain ON blockchain.chain_id = chain.id
		 WHERE blockchain.id = ?`, networkID).Row().Scan(&coinID); err != nil {
		return provisioning.AdmissionResult{}, fmt.Errorf("load the native coin: %w", err)
	}
	asset, err := assets.NewXRPLIssued(currency, revisionPinIssuer)
	if err != nil {
		return provisioning.AdmissionResult{}, fmt.Errorf("build the issued asset identity: %w", err)
	}
	return provisioning.AdmitCanonicalAsset(context.Background(), db,
		provisioning.AdmitAsset{
			BlockchainID: networkID, Asset: asset,
			AmountModel: ledger.AmountModelXRPLDecimal, CoinID: coinID,
			Owner: "revision-pin-test",
		}, xrplassets.Binding())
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
	networkID, assetID uuid.UUID, label string,
) error {
	_, err := store.CreateDepositWallet(
		context.Background(), admissionClaim(label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: label,
			AssetIDs: []uuid.UUID{assetID}, RequestedBy: "revision-pin-test",
		})
	return err
}

func createWithdrawal(
	store *repositories.SQLExternalAPIStore, assetID uuid.UUID, label string,
) error {
	_, err := store.CreateQueuedWithdrawal(
		context.Background(), admissionClaim(label),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "revision-pin-test",
		})
	return err
}

// A listing on a running deployment is usable before its scanner ticks, and after a restart.
func TestPublicCapabilityIsAssetExactAndAListingNeedsNoRestart(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	chain := provisionedXRPLChain(t, db, nodeURL, nil)
	issuedCapability := capabilityFor(t, chain, models.AssetStandardXRPLIssued)
	if issuedCapability.DepositEnabled {
		t.Fatal("XRPL advertised an issued deposit with no trust-line activation path")
	}
	if !issuedCapability.WithdrawalEnabled {
		t.Fatal("a composed XRPL outbound lane advertised no issued withdrawal, so " +
			"no issued payout could ever be created")
	}

	store := storeFor(t, db, chain)
	if err := createDepositWallet(
		store, networkID, nativeAssetID(networkID), "revision-pin-before-"+uuid.NewString(),
	); err != nil {
		t.Fatalf("a provisioned deployment refused its own native deposit: %v", err)
	}

	admitted := admitIssuedCurrency(t, db, networkID, "USD")
	if admitted.Revision != 2 {
		t.Fatalf("admission published revision %d, want 2", admitted.Revision)
	}
	var inert struct {
		State           string `gorm:"column:state"`
		DepositEnabled  bool   `gorm:"column:deposit_enabled"`
		WithdrawEnabled bool   `gorm:"column:withdraw_enabled"`
		SweepEnabled    bool   `gorm:"column:sweep_enabled"`
	}
	if err := db.Raw(`
		SELECT state, deposit_enabled, withdraw_enabled,
		       EXISTS (SELECT 1 FROM chain_sweep_policies WHERE chain_asset_id = asset.id)
		           AS sweep_enabled
		  FROM chain_assets AS asset WHERE asset.id = ?
	`, admitted.ChainAssetID).Scan(&inert).Error; err != nil {
		t.Fatalf("read the admitted asset state: %v", err)
	}
	if inert.State == string(models.ChainAssetStateActive) ||
		inert.DepositEnabled || inert.WithdrawEnabled || inert.SweepEnabled {
		t.Fatalf("admission was not inert: %+v", inert)
	}
	if _, err := ops.EnableAsset(context.Background(), db, ops.EnableAssetRequest{
		BlockchainID: networkID, ChainAssetID: admitted.ChainAssetID,
		Withdraw: true, Operator: "revision-pin-test", Reason: "fixture",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("enable the admitted asset: %v", err)
	}

	// Every asset moved to revision 2 and this scanner has not ticked to adopt it: both commands are taken.
	if err := createWithdrawal(store, admitted.ChainAssetID, "revision-pin-enabled-"+uuid.NewString()); err != nil {
		t.Fatalf("a withdrawal for an asset admitted after this process started: %v", err)
	}
	if err := createDepositWallet(
		store, networkID, nativeAssetID(networkID), "revision-pin-native-"+uuid.NewString()); err != nil {
		t.Fatalf("a native deposit right after the listing: %v", err)
	}

	restarted := provisionedXRPLChain(t, db, nodeURL, nil)
	restartedStore := storeFor(t, db, restarted)
	if err := createWithdrawal(
		restartedStore, admitted.ChainAssetID, "revision-pin-after-"+uuid.NewString(),
	); err != nil {
		t.Fatalf("the restarted deployment still refused the enabled asset: %v", err)
	}
	if err := createDepositWallet(
		restartedStore, networkID, nativeAssetID(networkID),
		"revision-pin-native-after-"+uuid.NewString(),
	); err != nil {
		t.Fatalf("the restarted deployment refused the native deposit: %v", err)
	}
}

// Staged deterministically: the admission fires on startup's first node call, inside Provision.
func TestAnAdmissionDuringStartupLetsTheStartupFinish(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	// Admission needs a revision to supersede, so the race needs a deployment that already ran once.
	provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)

	target, err := url.Parse(xrplSweepTestNode(t))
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
				admitted, admitErr = admitIssuedCurrencyErr(db, networkID, "USD")
			})
		default:
		}
		node.ServeHTTP(w, r)
	}))
	t.Cleanup(racing.Close)

	chain := &xrplChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
			"XRPL_WALLET_MNEMONIC":  xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":         racing.URL,
			"XRPL_OUTBOUND_ENABLED": "true",
		}),
	}); err != nil {
		t.Fatalf("process XRPL configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the XRPL chain: enabled=%v err=%v", enabled, err)
	}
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
	if err := createDepositWallet(storeFor(t, db, chain), networkID, nativeAssetID(networkID),
		"startup-race-"+uuid.NewString()); err != nil {
		t.Fatalf("the started deployment refused a native deposit: %v", err)
	}
}
