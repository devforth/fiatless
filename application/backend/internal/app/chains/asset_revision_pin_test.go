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

// revisionPinIssuer is the XRPL account whose IOU this fixture admits. Migration
// 92 refuses an issued currency whose issuer this deployment has not approved,
// so approving it is part of admitting one rather than an extra step.
const revisionPinIssuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

// provisionedXRPLChain runs the real startup sequence: env tags through
// envconfig, Init with a real wallet manager, then Provision against a real
// database and a real HTTP node. Nothing is injected and no chain field is
// assigned, so what the returned chain publishes is what a deployment publishes.
//
// Calling it twice against the same database is a RESTART of the same
// deployment: same mnemonic, same node, same network identity, a second process
// reading whatever the first left behind.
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

// loadXRPLChain stops one step short of Provision, so a caller that expects a
// refusal can assert which one it got rather than failing the fixture. The
// process mode is explicit because a MAINNET arm has to seed the custody binding
// in that same gap: mainnet never invents one, and the binding is derived from
// the wallet manager Init builds.
func loadXRPLChain(
	t *testing.T, chain *xrplChain, db *gorm.DB, nodeURL string,
	overrides map[string]string, mode config.Mode,
) {
	t.Helper()
	environment := map[string]string{
		"XRPL_WALLET_MNEMONIC":        xrplSweepProvisionMnemonic,
		"XRPL_NODE_URL":               nodeURL,
		"XRPL_CANONICAL_ENABLED":      "true",
		"XRPL_OUTBOUND_ENABLED":       "true",
		"XRPL_OUTBOUND_OWNER":         "xrpl-revision-pin-test",
		"XRPL_CHECKPOINT_MAXIMUM_AGE": "1h",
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

// storeFor builds the public API store exactly as NewRouter does, from the
// capabilities the chain module publishes about itself.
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

// admitIssuedCurrency runs the production admission path: it approves the
// issuer, publishes a superseding allowlist revision through
// provisioning.AdmitCanonicalAsset with the runtime's own binding, and adopts
// that revision onto every live row in the same transaction.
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

// admitIssuedCurrencyErr is the same admission without the testing.T, because
// the raced-startup test performs it from an HTTP handler goroutine, where
// t.Fatalf would neither stop that goroutine nor fail the test reliably.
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

// moneyRows counts the durable artifacts a public command creates. A refusal
// must leave every one of them untouched.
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
		context.Background(), admissionProjectID, admissionClaim(label),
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
		context.Background(), admissionProjectID, admissionClaim(label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "revision-pin-test",
		})
	return err
}

// TestPublicCapabilityIsAssetAndRevisionExactAcrossARestart is R0's asset- and
// revision-exactness proof, and it runs entirely through real composition: two
// real Provisions of the same deployment with a real operator admission between
// them.
//
// # What goes wrong without it
//
// Admitting an asset publishes a superseding allowlist revision and, in the same
// transaction, adopts it onto every chain_asset_states row and every checkpoint
// on that network. A process that started before it is pinned to the old
// revision in each of its four loaders — live parsing, bounded history, the
// withdrawal lane and the consolidation lane — and every one of those selectors
// requires an item's revision to equal the newest activated one. So the moment an
// operator enables the new asset, the public API would hand out a deposit address
// nothing in this process decodes and accept payouts nothing in this process can
// claim. Both failures are silent: the money arrives on chain and is never
// credited, and the withdrawal sits queued holding a reservation forever.
//
// The capability therefore carries the revision the loaders pinned, and the API
// refuses any asset whose state has moved past it — which is what makes
// enablement wait for the restart rather than take effect half-way.
func TestPublicCapabilityIsAssetAndRevisionExactAcrossARestart(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	// ── The deployment starts ───────────────────────────────────────────────
	chain := provisionedXRPLChain(t, db, nodeURL, nil)
	native := capabilityFor(t, chain, models.AssetStandardNative)
	if native.AllowlistRevision != 1 {
		t.Fatalf("first boot published allowlist revision %d, want the seeded 1",
			native.AllowlistRevision)
	}
	// An XRPL account cannot receive an IOU without a trust line, and nothing
	// here creates one for a deposit wallet. R7 builds that path; until then the
	// deposit must not be advertised, however the operator configures the chain.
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

	// ── An operator admits and enables a new asset while it runs ────────────
	admitted := admitIssuedCurrency(t, db, networkID, "USD")
	if admitted.Revision != 2 {
		t.Fatalf("admission published revision %d, want 2", admitted.Revision)
	}
	// Admission is inert: publishing a revision makes the runtime ABLE to decode
	// the asset, it does not make it spendable.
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

	// ── The running process must admit nothing at the new revision ──────────
	//
	// Not just the new asset: adoption moved EVERY asset state on the network to
	// revision 2, so the native asset this process was happily taking deposits
	// for a moment ago is now beyond it too. That is the correct answer — the
	// live scanner has already halted on the same drift — and it is why the
	// refusal has to come from the API rather than from a worker that quietly
	// never claims.
	before := moneyRowCounts(t, db)
	requireRuntimeRefusal(t, createWithdrawal(
		store, admitted.ChainAssetID, "revision-pin-enabled-"+uuid.NewString()),
		"a withdrawal for an asset admitted after this process started")
	requireRuntimeRefusal(t, createDepositWallet(
		store, networkID, nativeAssetID(networkID), "revision-pin-stale-"+uuid.NewString()),
		"a native deposit at a revision this process is not pinned to")
	// A refusal that still wrote its row would leave the very artifact the gate
	// exists to prevent: a queued withdrawal no worker claims, or a deposit
	// address handed out for an asset nothing decodes.
	if after := moneyRowCounts(t, db); after != before {
		t.Fatalf("refused commands still wrote money rows: %+v, want %+v", after, before)
	}

	// The capability the RUNNING process publishes still names revision 1: it
	// reports what its loaders hold, not what the database has moved on to.
	if again := capabilityFor(t, chain, models.AssetStandardNative); again.AllowlistRevision != 1 {
		t.Fatalf("a running process re-read its revision as %d", again.AllowlistRevision)
	}

	// ── One controlled restart pins the new revision everywhere ─────────────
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

// TestARaceBetweenEnablementAndStartupRefusesTheStartup covers the third case
// R0 names: an admission that activates WHILE a process is composing.
//
// There is no half of that a process can serve. Loaders built before the new
// revision decode the old asset set and loaders built after decode the new one,
// in the same process, and whichever number the capability then published would
// be wrong for some worker. The two reads that bracket composition are what
// detect it, and refusing startup is the only answer that leaves no worker
// running on a revision the API is not advertising.
//
// # How the race is staged
//
// Not by sleeping and not by calling pinAssetRevision: this is the real
// envconfig -> Init -> Provision, and the admission is a real
// AdmitCanonicalAsset on the same database. The trigger is the STARTUP'S OWN
// first node call, which the XRPL runtime makes between Provision's two
// revision reads — the fake node is the one boundary a test is allowed to mock,
// so hooking it turns "a concurrent operator" into a deterministic ordering
// instead of a flake. The admission therefore lands exactly inside the window,
// every run, on whatever machine.
func TestARaceBetweenEnablementAndStartupRefusesTheStartup(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	// A first deployment seeds allowlist revision 1. An asset cannot be admitted
	// onto a network that has no revision to supersede, so the race needs a
	// deployment that has already run once — which is also the only shape it
	// takes in production.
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
		// armed opens after Init, so the wallet manager's own node traffic
		// cannot fire the admission before Provision has read the revision.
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
			"XRPL_WALLET_MNEMONIC":        xrplSweepProvisionMnemonic,
			"XRPL_NODE_URL":               racing.URL,
			"XRPL_CANONICAL_ENABLED":      "true",
			"XRPL_OUTBOUND_ENABLED":       "true",
			"XRPL_OUTBOUND_OWNER":         "xrpl-revision-race-test",
			"XRPL_CHECKPOINT_MAXIMUM_AGE": "1h",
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

	// And the refusal is not merely returned. A composition root that ignored it
	// could still not build the public API: the capability a half-composed chain
	// publishes names no pinned revision, and the store refuses that outright
	// rather than silently advertising revision 0 to every merchant.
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

// TestPinAssetRevisionBoundaries covers the three startups a raced admission
// cannot produce: a fresh network seeding its own first revision, a network with
// no activated revision at all, and the ordinary quiet start. The raced case
// itself is proved through a real Provision above, not here.
func TestPinAssetRevisionBoundaries(t *testing.T) {
	// A fresh network has no revision until this process's own runtime seeds
	// one, and an asset cannot be admitted onto a network with no revision to
	// supersede, so 0 -> N is this process's own seeding rather than a race.
	if pinned, err := pinAssetRevision("XRPL", 0, 1); err != nil || pinned != 1 {
		t.Fatalf("a fresh deployment was refused its own first revision: %d, %v", pinned, err)
	}
	// Nothing published at all is not a capability. Publishing revision 0 would
	// compare unequal to every asset and close the chain for a reason no log
	// explains.
	if _, err := pinAssetRevision("XRPL", 0, 0); err == nil {
		t.Fatal("a chain with no activated allowlist revision published a capability")
	}
	// And the ordinary case: nothing moved.
	if pinned, err := pinAssetRevision("XRPL", 7, 7); err != nil || pinned != 7 {
		t.Fatalf("a quiet startup was refused: %d, %v", pinned, err)
	}
}
