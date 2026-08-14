package chains

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/bitcoinoutbound"
	"fiatless/internal/bitcoinutxo"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
)

// admissionProjectID is the default project migration 6 seeds. Every public API
// command is project-scoped.
var admissionProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// admissionRevision is the allowlist revision seedAdmissionNetwork writes on
// both the revision row and the asset state. The capability must name the same
// one: a process pinned to any other revision cannot decode the asset, and the
// store refuses it — which is what asset_revision_pin_test.go proves against a
// real Provision.
const admissionRevision = int64(1)

// admissionChain is one chain module's static identity (network, address
// family, a valid test-network destination), plus provision: the closure that
// drives it through the three states a replica can actually be in — before
// Provision, provisioned deposit-only (which is what the A0 mainnet
// containment refusals leave behind), and fully composed.
//
// # SCOPE, stated because the goal document is strict about it
//
// composed, depositOnly and bare are produced by provision through the real
// envconfig -> Init -> Provision sequence a deployment actually runs, reusing
// the fixtures already established for all four families in this package:
// provisionTronChain (tron_real_provision_test.go), provisionSolanaChain
// (real_provision_composition_test.go), provisionedXRPLChain/loadXRPLChain
// (asset_revision_pin_test.go), and newBitcoinContainmentChain
// (bitcoin_mainnet_containment_test.go). Nothing is injected: a fake node
// answers the RPCs a real one would, and Provision decides for itself what it
// composes.
//
// This closes the gap this comment used to record here: Tron and Solana had no
// such fixture when it was written; both do now, and
// TestTronProvisionPublishesItsTokenCapabilityHonestly /
// TestSolanaProvisionPublishesItsTokenCapabilityHonestly in
// token_capability_real_provision_test.go already provision both for real.
//
// bare is the one arm a live replica cannot actually present. It comes from
// calling that same Provision a third time with canonical explicitly disabled,
// which fails closed before composing anything — exactly as
// tron.go/solana.go/xrpl.go/bitcoin.go's own Provision doc says it must — and
// internal/app/app.go aborts startup the moment any chain's Provision returns
// an error, before the router or the public API store is ever built. So no
// running process hands this exact chain object to NewSQLExternalAPIStore; what
// bare proves instead is that the store's OWN intersection still fails closed
// if it is ever handed one anyway — defense in depth for a state a correct
// composition root should never reach. Its refusal is told apart from "no such
// asset" (requireRuntimeRefusal insists on that) only because composed's real
// Provision, moments earlier on this same database, already activated the
// asset bare is refusing.
//
// composed is additionally still a struct literal below, and chainCode,
// network and decimals stay populated for every chain: all four back
// published_asset_listing_test.go's Solana listing fixture, which reads
// admissionChains()'s "solana" entry directly, predates this conversion, and
// is out of its scope — its own comment records the same reason this one used
// to.
type admissionChain struct {
	name        string
	chainCode   string
	network     models.BlockchainNetwork
	networkID   uuid.UUID
	decimals    int
	addressType string
	// destination is a valid address on this chain's test network. It is
	// canonicalized by withdrawaldestination, so a wrong one fails as an invalid
	// destination rather than as a capability refusal.
	destination string

	// composed is read only by published_asset_listing_test.go's Solana
	// fixture; see the SCOPE note above. The admission matrix below uses
	// provision instead.
	composed Chain

	// provision drives a real envconfig -> Init -> Provision sequence three
	// times against the given, already seedBuiltinBindingNetworks-seeded
	// database, and returns the composed, deposit-only and bare chain objects
	// that sequence actually produces, in that order — so bare's Provision call
	// runs after composed's has already activated the native asset it refuses
	// against. See the SCOPE note above.
	provision func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain)
}

func admissionChains() []admissionChain {
	testnet := config.ModeTestnet
	return []admissionChain{
		{
			name: "tron", chainCode: "tron",
			network:   models.BlockchainNetwork(models.TronTestnetNile),
			networkID: constants.GetTronBlockchainID(models.TronTestnetNile),
			decimals:  6, addressType: "tron_base58check",
			destination: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := startTronCompositionNode(t, tronruntime.NileReference)
				composedChain, err := provisionTronChain(t, db, node, map[string]string{"TRON_OUTBOUND_ENABLED": "true"})
				if err != nil {
					t.Fatalf("provision composed Tron: %v", err)
				}
				depositOnlyChain, err := provisionTronChain(t, db, node, nil)
				if err != nil {
					t.Fatalf("provision deposit-only Tron: %v", err)
				}
				bareChain, err := provisionTronChain(t, db, node, map[string]string{"TRON_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, err, "TRON_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
		},
		{
			name: "solana", chainCode: "solana",
			network:   models.BlockchainNetwork(models.SolanaDevnet),
			networkID: constants.GetSolanaBlockchainID(models.SolanaDevnet),
			decimals:  9, addressType: "solana_base58",
			destination: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
			// Kept as a struct literal: published_asset_listing_test.go's Solana
			// listing fixture reads this field directly. See admissionChain's SCOPE
			// note above.
			composed: &solanaChain{
				cfg: solanaConfig{Mode: testnet}, bundle: &solanaruntime.Bundle{},
				withdrawalWorker: &solanaoutbound.Worker{},
				assetRevision:    admissionRevision,
			},
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := solanaCompositionNode(t)
				composedChain, err := provisionSolanaChain(t, db, node, map[string]string{"SOLANA_OUTBOUND_ENABLED": "true"})
				if err != nil {
					t.Fatalf("provision composed Solana: %v", err)
				}
				depositOnlyChain, err := provisionSolanaChain(t, db, node, nil)
				if err != nil {
					t.Fatalf("provision deposit-only Solana: %v", err)
				}
				bareChain, err := provisionSolanaChain(t, db, node, map[string]string{"SOLANA_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, err, "SOLANA_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
		},
		{
			name: "xrpl", chainCode: "xrpl",
			network:   models.BlockchainNetwork(models.XRPLTestnet),
			networkID: constants.GetXRPLBlockchainID(models.XRPLTestnet),
			decimals:  6, addressType: "xrpl_classic",
			destination: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				// XRPL_OUTBOUND_ENABLED defaults to "true" in loadXRPLChain's own
				// environment map (unlike the other three families' outbound flags),
				// so composed needs no override and depositOnly needs an explicit one.
				node := xrplSweepTestNode(t)
				composedChain := provisionedXRPLChain(t, db, node, nil)
				depositOnlyChain := provisionedXRPLChain(t, db, node, map[string]string{"XRPL_OUTBOUND_ENABLED": "false"})
				bareChain := &xrplChain{}
				loadXRPLChain(t, bareChain, db, node, map[string]string{"XRPL_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, bareChain.Provision(context.Background()), "XRPL_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
		},
		{
			name: "bitcoin", chainCode: "bitcoin",
			network:   models.BlockchainNetwork(models.BitcoinSignet),
			networkID: constants.GetBitcoinBlockchainID(models.BitcoinSignet),
			decimals:  8, addressType: "p2tr",
			destination: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
				composedChain := newBitcoinContainmentChain(t, db, testnet, node.URL, map[string]string{"BITCOIN_OUTBOUND_ENABLED": "true"})
				if err := composedChain.Provision(context.Background()); err != nil {
					t.Fatalf("provision composed Bitcoin: %v", err)
				}
				depositOnlyChain := newBitcoinContainmentChain(t, db, testnet, node.URL, nil)
				if err := depositOnlyChain.Provision(context.Background()); err != nil {
					t.Fatalf("provision deposit-only Bitcoin: %v", err)
				}
				bareChain := newBitcoinContainmentChain(t, db, testnet, node.URL, map[string]string{"BITCOIN_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, bareChain.Provision(context.Background()), "BITCOIN_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
		},
	}
}

// requireCanonicalDisabledRefusal insists Provision refused for the specific
// setting the bare arm turned off, not merely that some wiring failure
// happened — the same "which one, not merely that one fired" discipline
// requireRuntimeRefusal applies on the store side of the same arm.
func requireCanonicalDisabledRefusal(t *testing.T, err error, setting string) {
	t.Helper()
	if err == nil {
		t.Fatalf("provisioned successfully with %s=false", setting)
	}
	if !strings.Contains(err.Error(), setting) {
		t.Fatalf("refused with %q, which does not name %s", err, setting)
	}
}

// TestEveryCanonicalChainAdmitsItsNativeAsset is the composition-level proof
// that the public API can serve all five chains.
//
// Four of them could serve none of it: only evmChain implemented
// PublicAssetCapabilityProvider, CollectPublicAssetCapabilities silently skips a
// chain that does not, and the admission helpers then read the zero
// RuntimeAssetCapability — so every deposit-wallet and withdrawal request for
// Tron, Solana, XRPL and Bitcoin was refused as "runtime". On mainnet the
// legacy per-chain routes are not mounted at all, leaving no other way in: a
// stablecoin gateway that could not take a deposit.
//
// The ADMITTED direction is asserted first and for every chain, because a
// capability gate that can never open is indistinguishable from one that is
// merely closed today — the failure this codebase has shipped most often.
//
// Every arm below runs through real composition (see admissionChain's SCOPE
// comment for exactly how, and for bare's one caveat): this proves not only
// that the intersection reads the right flags, but that a real Provision
// produces the flags it reads.
func TestEveryCanonicalChainAdmitsItsNativeAsset(t *testing.T) {
	for _, chain := range admissionChains() {
		t.Run(chain.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			composed, depositOnly, bare := chain.provision(t, db)
			assetID := nativeAssetID(chain.networkID)

			// Fully composed: both money paths open.
			store := admissionStore(t, db, chain, composed)
			if err := admitDepositWallet(t, store, chain, assetID, "composed"); err != nil {
				t.Fatalf("a composed %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			if err := admitWithdrawal(t, store, chain, assetID, "composed"); err != nil {
				t.Fatalf("a composed %s withdrawal lane refused a withdrawal: %v", chain.name, err)
			}

			// Provisioned without a withdrawal lane — the shape the mainnet A0
			// containment refusals leave behind. Deposits must still work, and
			// the capability must report the absent lane rather than restate
			// the operator's switch.
			store = admissionStore(t, db, chain, depositOnly)
			if err := admitDepositWallet(t, store, chain, assetID, "deposit-only"); err != nil {
				t.Fatalf("a deposit-only %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t, admitWithdrawal(t, store, chain, assetID, "deposit-only"),
				chain.name+" withdrawal without a composed lane")

			// Canonical disabled: Provision refused before composing anything, so
			// this replica can neither observe a deposit nor pay one out, and it
			// advertises neither — even though the native asset composed's real
			// Provision, moments earlier on this same database, already activated.
			store = admissionStore(t, db, chain, bare)
			requireRuntimeRefusal(t, admitDepositWallet(t, store, chain, assetID, "bare"),
				chain.name+" deposit wallet without a canonical runtime")
			requireRuntimeRefusal(t, admitWithdrawal(t, store, chain, assetID, "bare"),
				chain.name+" withdrawal without a canonical runtime")
		})
	}
}

// TestBitcoinCapabilitiesFollowTheUTXOIngester.
//
// Tasks() schedules neither money lane without the ingester, and neither could
// do anything if it did: both spend a coin set only the ingester fills, so every
// request would report insufficient funds — a report identical to an empty
// wallet. Advertising a lane in that state promises work this replica performs
// nowhere.
func TestBitcoinCapabilitiesFollowTheUTXOIngester(t *testing.T) {
	chain := &bitcoinChain{
		cfg: bitcoinConfig{Mode: config.ModeTestnet}, bundle: &bitcoinruntime.Bundle{},
		withdrawalWorker: &bitcoinoutbound.Worker{}, sweepWorker: &bitcoinoutbound.Worker{},
	}
	capabilities := chain.PublicAssetCapabilities()
	if len(capabilities) != 1 {
		t.Fatalf("Bitcoin capabilities = %#v, want exactly the native asset", capabilities)
	}
	if !capabilities[0].DepositEnabled {
		t.Fatal("a provisioned Bitcoin runtime must still take deposits without the ingester")
	}
	if capabilities[0].WithdrawalEnabled || capabilities[0].SweepEnabled {
		t.Fatalf("Bitcoin advertised a spending lane with no UTXO ingester: %#v", capabilities[0])
	}

	chain.ingester = &bitcoinutxo.Ingester{}
	capabilities = chain.PublicAssetCapabilities()
	if !capabilities[0].WithdrawalEnabled || !capabilities[0].SweepEnabled {
		t.Fatalf("Bitcoin refused its own composed lanes: %#v", capabilities[0])
	}
}

// TestSolanaAdvertisesSPLExactlyAsFarAsTheLaneReaches.
//
// SPL sits on both sides of the line, and the two halves are decided by
// different facts.
//
// WITHDRAWAL is advertised: solanaoutbound's claim query reads
// `standard IN ('native','solana_spl')` and the signer builds TransferChecked,
// so a composed worker pays an SPL token out exactly as it pays SOL. Leaving it
// off would make the whole path unreachable — admission ANDs this capability
// with the database flag, and CreateQueuedWithdrawal is the only writer of
// withdrawals rows.
//
// DEPOSIT is not. An SPL balance lives in an associated token account that must
// exist and be rent-funded before a transfer can land, and nothing in this
// process creates one for a deposit wallet: allocation derives the owner address
// and stops. Advertising the deposit hands the merchant an address the cluster
// will reject every payment to. R6 builds that activation path; until it exists,
// this is the honest answer, and Token-2022 stays unadvertised entirely.
//
// SCOPE: this injects a bundle and a worker, so it checks the MAPPING from
// composed state to published capability — independent of and narrower than
// the admission matrix above, which now drives this same mapping through real
// composition (see admissionChain's SCOPE comment).
func TestSolanaAdvertisesSPLExactlyAsFarAsTheLaneReaches(t *testing.T) {
	chain := &solanaChain{
		cfg: solanaConfig{Mode: config.ModeTestnet}, bundle: &solanaruntime.Bundle{},
		withdrawalWorker: &solanaoutbound.Worker{}, assetRevision: admissionRevision,
	}
	found := false
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard == models.AssetStandardSolanaToken2022 {
			t.Fatal("Solana advertised Token-2022 before R6 completed its profile")
		}
		if capability.Standard != models.AssetStandardSolanaSPL {
			continue
		}
		found = true
		if capability.DepositEnabled {
			t.Fatal("Solana advertised an SPL deposit with no associated-token-account " +
				"activation path; every payment to that address would be rejected")
		}
		if !capability.WithdrawalEnabled {
			t.Fatalf("SPL capability = %#v, want withdrawal with a composed worker", capability)
		}
	}
	if !found {
		t.Fatal("Solana advertised no SPL capability; every SPL withdrawal would be refused")
	}
}

// seedAdmissionNetwork writes the durable half of the intersection: an active
// chain, this network under its canonical ID, and one active native asset with
// every persisted flag set. Everything the assertions then observe comes from
// the runtime side.
func seedAdmissionNetwork(t *testing.T, db *gorm.DB, chain admissionChain) uuid.UUID {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: chain.chainCode + "-native", Name: chain.chainCode,
		Symbol: strings.ToUpper(chain.chainCode[:3]), IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s coin: %v", chain.name, err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: chain.chainCode, Name: chain.chainCode,
		Symbol: strings.ToUpper(chain.chainCode[:3]), NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s chain: %v", chain.name, err)
	}
	// The blockchain row carries the module's own constant ID: the capability
	// names that network, and a fixture-invented UUID would make the whole
	// intersection miss for a reason that has nothing to do with capabilities.
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: chain.networkID, ChainID: chainID, Name: chain.name,
		Symbol: strings.ToUpper(chain.chainCode[:3]), Network: chain.network,
	}).Error; err != nil {
		t.Fatalf("seed %s network: %v", chain.name, err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: chain.networkID, Revision: 1,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: "sha256:admission-" + chain.networkID.String(),
		CreatedBy:   "public-asset-admission-test", ActivatedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed %s allowlist: %v", chain.name, err)
	}
	assetID := uuid.New()
	decimals := chain.decimals
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: chain.networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed %s native asset: %v", chain.name, err)
	}
	verifiedPosition := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: chain.networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed %s asset state: %v", chain.name, err)
	}
	return assetID
}

// admissionStore builds the public API store exactly as NewRouter does, from the
// capabilities one chain module publishes about itself.
func admissionStore(t *testing.T, db *gorm.DB, chain admissionChain, module Chain) *repositories.SQLExternalAPIStore {
	t.Helper()

	capabilities, err := CollectPublicAssetCapabilities([]Chain{module}, true)
	if err != nil {
		t.Fatalf("collect %s capabilities: %v", chain.name, err)
	}
	networkIDs := EnabledBlockchainIDs([]Chain{module})
	addressTypes := make(map[uuid.UUID]string, len(networkIDs))
	for _, networkID := range networkIDs {
		addressTypes[networkID] = chain.addressType
	}
	store, err := repositories.NewSQLExternalAPIStore(db, networkIDs, addressTypes, capabilities)
	if err != nil {
		t.Fatalf("construct %s external API store: %v", chain.name, err)
	}
	return store
}

func admitDepositWallet(t *testing.T, store *repositories.SQLExternalAPIStore, chain admissionChain, assetID uuid.UUID, state string) error {
	t.Helper()
	label := chain.name + "-deposit-" + state
	_, err := store.CreateQueuedDepositWallet(
		context.Background(), admissionProjectID, admissionClaim(label),
		repositories.CreateDepositWalletParams{
			NetworkID: chain.networkID, ExternalID: label,
			AssetIDs: []uuid.UUID{assetID}, RequestedBy: "public-asset-admission-test",
		})
	return err
}

func admitWithdrawal(t *testing.T, store *repositories.SQLExternalAPIStore, chain admissionChain, assetID uuid.UUID, state string) error {
	t.Helper()
	label := chain.name + "-withdrawal-" + state
	_, err := store.CreateQueuedWithdrawal(
		context.Background(), admissionProjectID, admissionClaim(label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: ledger.MustParseExactAmount("1"),
			DestinationAddress: chain.destination,
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "public-asset-admission-test",
		})
	return err
}

// requireRuntimeRefusal insists on the refusal the capability produces, not
// merely on failure. Every persisted flag in the fixture is set, so a refusal
// for any other reason — a mistyped asset id, an inactive chain — would pass a
// bare "err != nil" check while proving nothing about the runtime gate.
func requireRuntimeRefusal(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s was admitted; nothing on this replica can perform it", what)
	}
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("%s failed with %v, want an asset-capability refusal", what, err)
	}
	if !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("%s was refused by the database rather than by the runtime capability: %v", what, err)
	}
}

func admissionClaim(label string) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key: label, Operation: "POST /api/v1/test",
		RequestHash: sha256.Sum256([]byte(label)),
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
}
