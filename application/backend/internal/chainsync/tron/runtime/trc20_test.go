package runtime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	assetidentity "fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/tron"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	tronassets "fiatless/internal/chainsync/tron/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	core "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// admitTRC20 publishes a superseding allowlist revision containing the native
// asset and one TRC-20 token, which is how a token becomes canonical.
func admitTRC20(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	contract string,
	decimals int,
) uuid.UUID {
	t.Helper()
	identity, err := assetidentity.NewTronTRC20(contract)
	if err != nil {
		t.Fatalf("canonical TRC-20 identity: %v", err)
	}
	tokenID := provisioning.DeriveCanonicalAssetID(blockchainID, identity.Key().String())
	nativeID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	var native models.CanonicalAsset
	if err := db.First(&native, "id = ?", nativeID).Error; err != nil {
		t.Fatalf("load provisioned native asset: %v", err)
	}

	type entry struct {
		AssetID     uuid.UUID       `json:"asset_id"`
		AssetKey    string          `json:"asset_key"`
		Standard    string          `json:"standard"`
		AmountModel string          `json:"amount_model"`
		Decimals    int             `json:"decimals"`
		Identity    json.RawMessage `json:"identity"`
	}
	manifest, err := json.Marshal([]entry{
		{
			AssetID: nativeID, AssetKey: "native",
			Standard:    string(models.AssetStandardNative),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    *native.Decimals, Identity: json.RawMessage(native.Identity),
		},
		{
			AssetID: tokenID, AssetKey: identity.Key().String(),
			Standard:    string(models.AssetStandardTronTRC20),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    decimals, Identity: identity.IdentityJSON(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	now := time.Now().UTC()
	revision := models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 2, Manifest: datatypes.JSON(manifest),
		AssetCount: 2, ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy: "trc20-admission-test", ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}
	if err := db.Create(&revision).Error; err != nil {
		t.Fatalf("publish superseding revision: %v", err)
	}
	token := models.CanonicalAsset{
		ID: tokenID, CoinID: native.CoinID, BlockchainID: blockchainID,
		AssetKey: identity.Key().String(), Standard: models.AssetStandardTronTRC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON(identity.IdentityJSON()), RegisteredRevision: 2,
	}
	if err := db.Create(&token).Error; err != nil {
		t.Fatalf("register TRC-20 asset: %v", err)
	}
	return tokenID
}

// tronContractAddress derives a valid base58check address from a seed byte.
func tronContractAddress(t *testing.T, seed byte) string {
	t.Helper()
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	address, err := tron.NormalizeAddress(hex.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func provisionedTronNetwork(t *testing.T) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
	}, testConfig("trc20-test"))
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}
	return db, blockchainID
}

// TestAdmittedTRC20AssetBecomesDecodable proves the admission path: a TRC-20
// asset published in a superseding allowlist revision is loaded into the Tron
// runtime's decoder, and a transfer of it produces signed ledger effects
// against the admitted asset.
func TestAdmittedTRC20AssetBecomesDecodable(t *testing.T) {
	db, blockchainID := provisionedTronNetwork(t)
	contract := tronContractAddress(t, 0xaa)
	tokenID := admitTRC20(t, db, blockchainID, contract, 6)

	snapshot, err := tronassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("load Tron runtime assets: %v", err)
	}
	if snapshot.Revision != 2 {
		t.Fatalf("snapshot revision = %d, want the superseding revision", snapshot.Revision)
	}
	admitted, ok := snapshot.Tokens[contract]
	if !ok {
		t.Fatalf("admitted contract %s is missing from %v", contract, snapshot.Tokens)
	}
	if admitted.ChainAssetID != tokenID || admitted.Decimals != 6 {
		t.Fatalf("admitted asset = %#v", admitted)
	}

	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatalf("build decoder from snapshot: %v", err)
	}
	sender, payee := tronContractAddress(t, 0x11), tronContractAddress(t, 0x22)
	target := contract
	decoded, err := decoder.Decode(tron.Observation{
		TxHash: "0x" + strings.Repeat("1", 64), BlockHash: "0x" + strings.Repeat("2", 64),
		BlockNumber: 5, ContractType: tron.ContractTypeTriggerSmart,
		From: sender, To: &target, ValueSun: "0", FeeSun: "3400", Succeeded: true,
		Logs: []tron.LogObservation{{
			ContractAddress: contract, LogIndex: 0,
			Data: "0x" + strings.Repeat("0", 58) + "0f4240", // 1_000_000
			Topics: []string{
				tron.TRC20TransferTopic,
				topicOf(t, sender), topicOf(t, payee),
			},
		}},
	})
	if err != nil {
		t.Fatalf("decode admitted TRC-20 transfer: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %d, want the token transfer and its fee", len(decoded.Events))
	}
	transfer := decoded.Events[0]
	if transfer.EventKind != tron.EventKindTRC20Transfer || len(transfer.Effects) != 2 {
		t.Fatalf("token event = %#v", transfer)
	}
	if transfer.Effects[0].ChainAssetID != tokenID ||
		transfer.Effects[1].ChainAssetID != tokenID {
		t.Fatal("token effects did not use the admitted asset")
	}
	if transfer.Effects[0].RawAmount != "-1000000" ||
		transfer.Effects[1].RawAmount != "1000000" {
		t.Fatalf("token amounts = %s / %s",
			transfer.Effects[0].RawAmount, transfer.Effects[1].RawAmount)
	}
	// One token at 6 decimals.
	if transfer.Effects[1].Amount.String() != "1" {
		t.Fatalf("token credit = %s, want 1", transfer.Effects[1].Amount.String())
	}
}

// TestUnadmittedTRC20AssetIsInvisible is the other half of the guarantee: the
// identical transfer of a token nobody admitted produces no canonical value.
// That is what keeps an arbitrary contract off a project's books.
func TestUnadmittedTRC20AssetIsInvisible(t *testing.T) {
	db, blockchainID := provisionedTronNetwork(t)

	snapshot, err := tronassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("load Tron runtime assets: %v", err)
	}
	if len(snapshot.Tokens) != 0 {
		t.Fatalf("a freshly provisioned network already admits %d tokens", len(snapshot.Tokens))
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatal(err)
	}

	contract := tronContractAddress(t, 0xaa)
	sender, payee := tronContractAddress(t, 0x11), tronContractAddress(t, 0x22)
	target := contract
	decoded, err := decoder.Decode(tron.Observation{
		TxHash: "0x" + strings.Repeat("3", 64), BlockHash: "0x" + strings.Repeat("4", 64),
		BlockNumber: 6, ContractType: tron.ContractTypeTriggerSmart,
		From: sender, To: &target, ValueSun: "0", FeeSun: "0", Succeeded: true,
		Logs: []tron.LogObservation{{
			ContractAddress: contract, LogIndex: 0,
			Data: "0x" + strings.Repeat("0", 58) + "0f4240",
			Topics: []string{
				tron.TRC20TransferTopic,
				topicOf(t, sender), topicOf(t, payee),
			},
		}},
	})
	if err != nil {
		t.Fatalf("decode unadmitted TRC-20 transfer: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("an unadmitted token produced %d events", len(decoded.Events))
	}
}

// TestRuntimeRefusesAnUnsupportedAssetStandard proves the loader fails closed:
// an asset the decoder cannot see is money the ledger would never record, so
// the whole snapshot is refused rather than the asset silently dropped.
func TestRuntimeRefusesAnUnsupportedAssetStandard(t *testing.T) {
	db, blockchainID := provisionedTronNetwork(t)
	nativeID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var native models.CanonicalAsset
	if err := db.First(&native, "id = ?", nativeID).Error; err != nil {
		t.Fatal(err)
	}

	// An ERC-20 asset on a Tron network: a real misconfiguration, and one the
	// Tron decoder has no way to parse.
	foreignID := provisioning.DeriveCanonicalAssetID(blockchainID, "evm:erc20:foreign")
	decimals := 18
	identity := json.RawMessage(`{"contract_address":"0x` + strings.Repeat("a", 40) + `"}`)
	type entry struct {
		AssetID     uuid.UUID       `json:"asset_id"`
		AssetKey    string          `json:"asset_key"`
		Standard    string          `json:"standard"`
		AmountModel string          `json:"amount_model"`
		Decimals    int             `json:"decimals"`
		Identity    json.RawMessage `json:"identity"`
	}
	manifest, err := json.Marshal([]entry{
		{
			AssetID: nativeID, AssetKey: "native",
			Standard:    string(models.AssetStandardNative),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    *native.Decimals, Identity: json.RawMessage(native.Identity),
		},
		{
			AssetID: foreignID, AssetKey: "evm:erc20:foreign",
			Standard:    string(models.AssetStandardEVMERC20),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    decimals, Identity: identity,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	now := time.Now().UTC()
	if err := db.Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 2, Manifest: datatypes.JSON(manifest),
		AssetCount: 2, ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy: "trc20-admission-test", ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}).Error; err != nil {
		t.Fatalf("publish foreign-standard revision: %v", err)
	}
	if err := db.Create(&models.CanonicalAsset{
		ID: foreignID, CoinID: native.CoinID, BlockchainID: blockchainID,
		AssetKey: "evm:erc20:foreign", Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON(identity), RegisteredRevision: 2,
	}).Error; err != nil {
		t.Fatalf("register foreign asset: %v", err)
	}

	if _, err := tronassets.Load(context.Background(), db, blockchainID); err == nil ||
		!strings.Contains(err.Error(), "unsupported standard") {
		t.Fatalf("loader accepted a foreign asset standard: %v", err)
	}
}

func topicOf(t *testing.T, base58 string) string {
	t.Helper()
	for seed := 0; seed < 256; seed++ {
		raw := make([]byte, 21)
		raw[0] = 0x41
		raw[20] = byte(seed)
		candidate, err := tron.NormalizeAddress(hex.EncodeToString(raw))
		if err == nil && candidate == base58 {
			return "0x" + strings.Repeat("0", 24) + hex.EncodeToString(raw[1:])
		}
	}
	t.Fatalf("no seed produces address %s", base58)
	return ""
}
