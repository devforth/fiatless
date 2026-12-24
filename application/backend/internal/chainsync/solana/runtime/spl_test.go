package runtime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	assetidentity "github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	solanaassets "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func provisionedSolanaNetwork(t *testing.T) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNewNetwork(t, db)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID,
		Namespace:    solanaruntime.Namespace, Reference: solanaruntime.DevnetReference,
		NativeDecimals: solanaruntime.NativeDecimals, RequiredConfirmations: 1,
		ProvisioningReason: "spl admission test", VerificationSource: "test",
	}}, "spl-admission-test"); err != nil {
		t.Fatalf("provision Solana canonical configuration: %v", err)
	}
	return db, blockchainID
}

type manifestEntry struct {
	AssetID     uuid.UUID       `json:"asset_id"`
	AssetKey    string          `json:"asset_key"`
	Standard    string          `json:"standard"`
	AmountModel string          `json:"amount_model"`
	Decimals    int             `json:"decimals"`
	Identity    json.RawMessage `json:"identity"`
}

func publishRevision2(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	assetKey string,
	standard models.AssetStandard,
	identity json.RawMessage,
	decimals int,
) uuid.UUID {
	t.Helper()
	nativeID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	tokenID := provisioning.DeriveCanonicalAssetID(blockchainID, assetKey)

	var native models.CanonicalAsset
	if err := db.First(&native, "id = ?", nativeID).Error; err != nil {
		t.Fatalf("load provisioned native asset: %v", err)
	}
	manifest, err := json.Marshal([]manifestEntry{
		{
			AssetID: nativeID, AssetKey: "native",
			Standard:    string(models.AssetStandardNative),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    *native.Decimals, Identity: json.RawMessage(native.Identity),
		},
		{
			AssetID: tokenID, AssetKey: assetKey,
			Standard:    string(standard),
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
		ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy:   "spl-admission-test", ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}).Error; err != nil {
		t.Fatalf("publish superseding revision: %v", err)
	}
	if err := db.Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: native.CoinID, BlockchainID: blockchainID,
		AssetKey: assetKey, Standard: standard,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON(identity), RegisteredRevision: 2,
		State: models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatalf("register token asset: %v", err)
	}
	return tokenID
}

// The decode below makes this fail on the wrong key; loading alone would pass silently.
func TestAdmittedSPLAssetIsKeyedByItsMint(t *testing.T) {
	db, blockchainID := provisionedSolanaNetwork(t)
	mint := solanago.NewWallet().PublicKey().String()
	identity, err := assetidentity.NewSolanaFungible(
		string(assetidentity.SolanaOriginalTokenProgram), mint)
	if err != nil {
		t.Fatalf("canonical SPL identity: %v", err)
	}
	assetKey := identity.Key().String()
	if assetKey == mint {
		t.Fatal("the fixture cannot tell the asset key and the mint apart")
	}
	tokenID := publishRevision2(t, db, blockchainID, assetKey,
		models.AssetStandardSolanaSPL, identity.IdentityJSON(), 6)

	snapshot, err := solanaassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("load Solana runtime assets: %v", err)
	}
	if snapshot.Revision != 2 {
		t.Fatalf("snapshot revision = %d, want the superseding revision", snapshot.Revision)
	}
	if _, keyedByAssetKey := snapshot.Tokens[assetKey]; keyedByAssetKey {
		t.Fatalf("snapshot is keyed by the asset key %q, which no token balance reports", assetKey)
	}
	admitted, ok := snapshot.Tokens[mint]
	if !ok {
		t.Fatalf("admitted mint %s is missing from %v", mint, snapshot.Tokens)
	}
	if admitted.ChainAssetID != tokenID || admitted.Decimals != 6 {
		t.Fatalf("admitted asset = %#v", admitted)
	}

	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatalf("build decoder from snapshot: %v", err)
	}
	payer := solanago.NewWallet().PublicKey().String()
	owner := solanago.NewWallet().PublicKey().String()
	tokenAccount := solanago.NewWallet().PublicKey().String()
	decoded, err := decoder.Decode(chainsolana.Observation{
		Signature: "0x" + strings.Repeat("a1", 64),
		BlockHash: "0x" + strings.Repeat("b2", 32),
		Slot:      200, TransactionIndex: 0, Succeeded: true,
		AccountKeys: []string{payer, tokenAccount},
		PreBalances: []uint64{1_000, 2_039_280}, PostBalances: []uint64{1_000, 2_039_280},
		PostTokenBalances: []chainsolana.TokenBalance{{
			AccountIndex: 1, Mint: mint, Owner: &owner, RawAmount: "1500000", Decimals: 6,
		}},
	})
	if err != nil {
		t.Fatalf("decode admitted SPL transfer: %v", err)
	}
	if len(decoded.Events) != 1 {
		t.Fatalf("events = %d, want exactly the SPL transfer; an admitted token was not decoded",
			len(decoded.Events))
	}
	event := decoded.Events[0]
	if event.EventKind != chainsolana.EventKindSPLTransfer || len(event.Effects) != 1 {
		t.Fatalf("SPL event = %#v", event)
	}
	if event.Effects[0].Address != owner {
		t.Fatalf("SPL credit address = %s, want the token account owner %s",
			event.Effects[0].Address, owner)
	}
	if event.Effects[0].ChainAssetID != tokenID || event.Effects[0].RawAmount != "1500000" {
		t.Fatalf("SPL effect = %#v", event.Effects[0])
	}
	if event.Effects[0].Amount.String() != "1.5" {
		t.Fatalf("SPL credit = %s, want 1.5 at 6 decimals", event.Effects[0].Amount.String())
	}
}

func TestUnadmittedSPLMintIsInvisible(t *testing.T) {
	db, blockchainID := provisionedSolanaNetwork(t)
	snapshot, err := solanaassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("load Solana runtime assets: %v", err)
	}
	if len(snapshot.Tokens) != 0 {
		t.Fatalf("a freshly provisioned network already admits %d mints", len(snapshot.Tokens))
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatal(err)
	}
	owner := solanago.NewWallet().PublicKey().String()
	decoded, err := decoder.Decode(chainsolana.Observation{
		Signature: "0x" + strings.Repeat("c3", 64),
		BlockHash: "0x" + strings.Repeat("d4", 32),
		Slot:      201, Succeeded: true,
		AccountKeys: []string{
			solanago.NewWallet().PublicKey().String(),
			solanago.NewWallet().PublicKey().String(),
		},
		PreBalances: []uint64{1_000, 2_039_280}, PostBalances: []uint64{1_000, 2_039_280},
		PostTokenBalances: []chainsolana.TokenBalance{{
			AccountIndex: 1, Mint: solanago.NewWallet().PublicKey().String(),
			Owner: &owner, RawAmount: "1500000", Decimals: 6,
		}},
	})
	if err != nil {
		t.Fatalf("decode unadmitted SPL transfer: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("an unadmitted mint produced %d events", len(decoded.Events))
	}
}

// Token-2022 is deliberately absent: it is quarantined per asset, not refused.
func TestLoaderFailsClosedOnStandardsTheDecoderCannotSee(t *testing.T) {
	for _, test := range []struct {
		name     string
		standard models.AssetStandard
		build    func(t *testing.T) (assetKey string, identity json.RawMessage, decimals int)
	}{
		{
			name: "foreign chain standard", standard: models.AssetStandardEVMERC20,
			build: func(*testing.T) (string, json.RawMessage, int) {
				return "evm:erc20:foreign",
					json.RawMessage(`{"contract_address":"0x` + strings.Repeat("a", 40) + `"}`), 18
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, blockchainID := provisionedSolanaNetwork(t)
			assetKey, identity, decimals := test.build(t)
			publishRevision2(t, db, blockchainID, assetKey, test.standard, identity, decimals)

			_, err := solanaassets.Load(context.Background(), db, blockchainID)
			if err == nil || !strings.Contains(err.Error(), "unsupported standard") {
				t.Fatalf("loader accepted %s: %v", test.name, err)
			}
		})
	}
}

func TestSPLBindingRefusesANonCanonicalStoredIdentity(t *testing.T) {
	mint := solanago.NewWallet().PublicKey().String()
	canonical, err := assetidentity.NewSolanaFungible(
		string(assetidentity.SolanaOriginalTokenProgram), mint)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name     string
		assetKey string
		identity json.RawMessage
	}{
		{
			name: "asset key is the bare mint", assetKey: mint,
			identity: canonical.IdentityJSON(),
		},
		{
			name:     "asset key names a different mint",
			assetKey: "solana:" + string(assetidentity.SolanaOriginalTokenProgram) + ":" + solanago.NewWallet().PublicKey().String(),
			identity: canonical.IdentityJSON(),
		},
		{
			name: "program contradicts the standard", assetKey: canonical.Key().String(),
			identity: json.RawMessage(`{"token_program_id":"` +
				string(assetidentity.SolanaToken2022Program) + `","mint":"` + mint + `"}`),
		},
		{
			name: "unknown token program", assetKey: canonical.Key().String(),
			identity: json.RawMessage(`{"token_program_id":"` +
				solanago.NewWallet().PublicKey().String() + `","mint":"` + mint + `"}`),
		},
		{
			name: "identity carries an unexpected field", assetKey: canonical.Key().String(),
			identity: json.RawMessage(`{"token_program_id":"` +
				string(assetidentity.SolanaOriginalTokenProgram) +
				`","mint":"` + mint + `","decimals":6}`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, blockchainID := provisionedSolanaNetwork(t)
			publishRevision2(t, db, blockchainID, test.assetKey,
				models.AssetStandardSolanaSPL, test.identity, 6)

			_, err := solanaassets.Load(context.Background(), db, blockchainID)
			if err == nil {
				t.Fatal("the loader accepted a non-canonical stored identity")
			}
			// Assert which failure: any error would also pass on a fixture typo.
			if !strings.Contains(err.Error(), "identity is not canonical") {
				t.Fatalf("error = %v, want the binding's identity rejection", err)
			}
		})
	}
}
