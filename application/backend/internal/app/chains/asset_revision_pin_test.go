package chains

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	xrplassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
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

// Stops before Provision: a mainnet arm must seed the custody binding in between, as mainnet never invents one.
func loadXRPLChain(
	t *testing.T, chain *xrplChain, db *gorm.DB, nodeURL string,
	overrides map[string]string, mode config.Mode,
) {
	t.Helper()
	environment := map[string]string{
		"XRPL_WALLET_MNEMONIC":   xrplSweepProvisionMnemonic,
		"XRPL_NODE_URL":          nodeURL,
		"XRPL_CANONICAL_ENABLED": "true",
		"XRPL_OUTBOUND_ENABLED":  "true",
	}
	if mode == config.ModeMainnet {
		environment["XRPL_WALLET_MNEMONIC"] = mainnetTestMnemonic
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
	capabilities, err := CollectPublicAssetCapabilities([]Chain{chain}, true)
	if err != nil {
		t.Fatalf("collect capabilities: %v", err)
	}
	networkIDs := EnabledBlockchainIDs([]Chain{chain})
	addressTypes := make(map[uuid.UUID]string, len(networkIDs))
	for _, networkID := range networkIDs {
		addressTypes[networkID] = "xrpl_classic"
	}
	store, err := repositories.NewSQLExternalAPIStore(db, networkIDs, addressTypes, capabilities)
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

func nativeAssetID(networkID uuid.UUID) uuid.UUID {
	return provisioning.DeriveCanonicalAssetID(networkID, "native")
}

type moneyRows struct {
	depositWallets, requestedAssets, withdrawals, reservations, outbox int64
}

func moneyRowCounts(t *testing.T, db *gorm.DB) moneyRows {
	t.Helper()
	counts := moneyRows{}
	for table, target := range map[string]*int64{
		"deposit_wallets":                 &counts.depositWallets,
		"deposit_wallet_requested_assets": &counts.requestedAssets,
		"withdrawals":                     &counts.withdrawals,
		"withdrawal_reservations":         &counts.reservations,
		"outbox_events":                   &counts.outbox,
	} {
		if err := db.Table(table).Count(target).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
	}
	return counts
}

func createDepositWallet(
	store *repositories.SQLExternalAPIStore,
	networkID, assetID uuid.UUID, label string,
) error {
	_, err := store.CreateQueuedDepositWallet(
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
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "revision-pin-test",
		})
	return err
}

func TestPublicCapabilityIsAssetAndRevisionExactAcrossARestart(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	chain := provisionedXRPLChain(t, db, nodeURL, nil)
	native := capabilityFor(t, chain, models.AssetStandardNative)
	if native.AllowlistRevision != 1 {
		t.Fatalf("first boot published allowlist revision %d, want the seeded 1",
			native.AllowlistRevision)
	}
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
		SELECT state, deposit_enabled, withdraw_enabled, sweep_enabled
		  FROM chain_asset_states WHERE chain_asset_id = ?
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

	// Every asset moved to revision 2 and this scanner has not ticked to adopt it, so even native is refused.
	before := moneyRowCounts(t, db)
	requireRuntimeRefusal(t, createWithdrawal(
		store, admitted.ChainAssetID, "revision-pin-enabled-"+uuid.NewString()),
		"a withdrawal for an asset admitted after this process started")
	requireRuntimeRefusal(t, createDepositWallet(
		store, networkID, nativeAssetID(networkID), "revision-pin-stale-"+uuid.NewString()),
		"a native deposit at a revision this process is not pinned to")
	if after := moneyRowCounts(t, db); after != before {
		t.Fatalf("refused commands still wrote money rows: %+v, want %+v", after, before)
	}

	if again := capabilityFor(t, chain, models.AssetStandardNative); again.AllowlistRevision != 1 {
		t.Fatalf("a running process re-read its revision as %d", again.AllowlistRevision)
	}

	restarted := provisionedXRPLChain(t, db, nodeURL, nil)
	if pinned := capabilityFor(t, restarted, models.AssetStandardNative); pinned.AllowlistRevision != 2 {
		t.Fatalf("the restarted process pinned revision %d, want 2", pinned.AllowlistRevision)
	}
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

// Staged deterministically: the admission fires on startup's first node call, between Provision's two revision reads.
func TestARaceBetweenEnablementAndStartupRefusesTheStartup(t *testing.T) {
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
			"XRPL_WALLET_MNEMONIC":   xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":          racing.URL,
			"XRPL_CANONICAL_ENABLED": "true",
			"XRPL_OUTBOUND_ENABLED":  "true",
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
		t.Fatalf("the raced admission published revision %d, want 2; the startup would "+
			"then see an unchanged pair and this test would prove nothing",
			admitted.Revision)
	}
	if provisionErr == nil {
		t.Fatal("a process whose loaders were composed across two allowlist revisions " +
			"started; some of its decoders cannot see the admitted asset and the " +
			"public API would advertise a revision no single worker is on")
	}
	for _, want := range []string{"1", "2", "Restart"} {
		if !strings.Contains(provisionErr.Error(), want) {
			t.Fatalf("refusal %q does not name %q, so an operator cannot act on it",
				provisionErr, want)
		}
	}

	capabilities, err := CollectPublicAssetCapabilities([]Chain{chain}, true)
	if err != nil {
		t.Fatalf("collect the refused chain's capabilities: %v", err)
	}
	if _, err := repositories.NewSQLExternalAPIStore(
		db, EnabledBlockchainIDs([]Chain{chain}),
		map[uuid.UUID]string{networkID: "xrpl_classic"}, capabilities,
	); err == nil && len(capabilities) != 0 {
		t.Fatal("the public API store was built from a startup that refused to pin a " +
			"revision")
	}
}

func TestPinAssetRevisionBoundaries(t *testing.T) {
	if pinned, err := pinAssetRevision("XRPL", 0, 1); err != nil || pinned != 1 {
		t.Fatalf("a fresh deployment was refused its own first revision: %d, %v", pinned, err)
	}
	if _, err := pinAssetRevision("XRPL", 0, 0); err == nil {
		t.Fatal("a chain with no activated allowlist revision published a capability")
	}
	if pinned, err := pinAssetRevision("XRPL", 7, 7); err != nil || pinned != 7 {
		t.Fatalf("a quiet startup was refused: %d, %v", pinned, err)
	}
}
