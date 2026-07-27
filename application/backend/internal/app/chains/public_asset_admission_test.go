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
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"
)

// admissionProjectID is the default project migration 6 seeds. Every public API
// command is project-scoped.
var admissionProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// admissionChain is one chain module observed in the three states a replica can
// actually be in: before Provision, provisioned deposit-only (which is what the
// A0 mainnet containment refusals leave behind), and fully composed.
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

	bare, depositOnly, composed Chain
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
			bare:        &tronChain{cfg: tronConfig{Mode: testnet}},
			depositOnly: &tronChain{cfg: tronConfig{Mode: testnet}, bundle: &tronruntime.Bundle{}},
			composed: &tronChain{
				cfg: tronConfig{Mode: testnet}, bundle: &tronruntime.Bundle{},
				withdrawalWorker: &tronoutbound.Worker{},
			},
		},
		{
			name: "solana", chainCode: "solana",
			network:   models.BlockchainNetwork(models.SolanaDevnet),
			networkID: constants.GetSolanaBlockchainID(models.SolanaDevnet),
			decimals:  9, addressType: "solana_base58",
			destination: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
			bare:        &solanaChain{cfg: solanaConfig{Mode: testnet}},
			depositOnly: &solanaChain{cfg: solanaConfig{Mode: testnet}, bundle: &solanaruntime.Bundle{}},
			composed: &solanaChain{
				cfg: solanaConfig{Mode: testnet}, bundle: &solanaruntime.Bundle{},
				withdrawalWorker: &solanaoutbound.Worker{},
			},
		},
		{
			name: "xrpl", chainCode: "xrpl",
			network:   models.BlockchainNetwork(models.XRPLTestnet),
			networkID: constants.GetXRPLBlockchainID(models.XRPLTestnet),
			decimals:  6, addressType: "xrpl_classic",
			destination: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			bare:        &xrplChain{cfg: xrplConfig{Mode: testnet}},
			depositOnly: &xrplChain{cfg: xrplConfig{Mode: testnet}, bundle: &xrplruntime.Bundle{}},
			composed: &xrplChain{
				cfg: xrplConfig{Mode: testnet}, bundle: &xrplruntime.Bundle{},
				withdrawalWorker: &xrploutbound.Worker{},
			},
		},
		{
			name: "bitcoin", chainCode: "bitcoin",
			network:   models.BlockchainNetwork(models.BitcoinSignet),
			networkID: constants.GetBitcoinBlockchainID(models.BitcoinSignet),
			decimals:  8, addressType: "p2tr",
			destination: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
			bare:        &bitcoinChain{cfg: bitcoinConfig{Mode: testnet}},
			depositOnly: &bitcoinChain{
				cfg: bitcoinConfig{Mode: testnet}, bundle: &bitcoinruntime.Bundle{},
				ingester: &bitcoinutxo.Ingester{},
			},
			composed: &bitcoinChain{
				cfg: bitcoinConfig{Mode: testnet}, bundle: &bitcoinruntime.Bundle{},
				ingester: &bitcoinutxo.Ingester{}, withdrawalWorker: &bitcoinoutbound.Worker{},
			},
		},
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
func TestEveryCanonicalChainAdmitsItsNativeAsset(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	for _, chain := range admissionChains() {
		t.Run(chain.name, func(t *testing.T) {
			assetID := seedAdmissionNetwork(t, db, chain)

			// Fully composed: both money paths open.
			store := admissionStore(t, db, chain, chain.composed)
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
			store = admissionStore(t, db, chain, chain.depositOnly)
			if err := admitDepositWallet(t, store, chain, assetID, "deposit-only"); err != nil {
				t.Fatalf("a deposit-only %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t, admitWithdrawal(t, store, chain, assetID, "deposit-only"),
				chain.name+" withdrawal without a composed lane")

			// Nothing composed: this replica can neither observe a deposit nor
			// pay one out, so it advertises neither.
			store = admissionStore(t, db, chain, chain.bare)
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
// This test used to assert deposit-only, because solanaoutbound's claim query
// selected asset.standard = 'native' alone and advertising SPL withdrawals
// would have admitted money no lane could claim. That query now reads
// `standard IN ('native','solana_spl')` and the signer builds TransferChecked,
// so the capability follows the lane: withdrawals are advertised exactly when
// this replica composed a worker that can execute them.
//
// The direction that matters has not changed — the capability must never
// promise more than the lane delivers — only which side of it SPL sits on.
func TestSolanaAdvertisesSPLExactlyAsFarAsTheLaneReaches(t *testing.T) {
	chain := &solanaChain{
		cfg: solanaConfig{Mode: config.ModeTestnet}, bundle: &solanaruntime.Bundle{},
		withdrawalWorker: &solanaoutbound.Worker{},
	}
	found := false
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard != models.AssetStandardSolanaSPL {
			continue
		}
		found = true
		if !capability.DepositEnabled || !capability.WithdrawalEnabled {
			t.Fatalf("SPL capability = %#v, want deposit and withdrawal with a composed worker", capability)
		}
	}
	if !found {
		t.Fatal("Solana advertised no SPL capability; every SPL deposit wallet would be refused")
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
