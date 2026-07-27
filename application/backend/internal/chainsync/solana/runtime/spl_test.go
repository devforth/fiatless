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
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	solanaassets "fiatless/internal/chainsync/solana/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// provisionedSolanaNetwork seeds only the canonical configuration, without a
// node: the asset snapshot is read from the database and needs no RPC at all.
func provisionedSolanaNetwork(t *testing.T) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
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

// publishRevision2 writes a superseding allowlist revision holding the native
// asset plus one token, which is how a token becomes canonical.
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
		AssetCount: 2, ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy: "spl-admission-test", ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}).Error; err != nil {
		t.Fatalf("publish superseding revision: %v", err)
	}
	if err := db.Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: native.CoinID, BlockchainID: blockchainID,
		AssetKey: assetKey, Standard: standard,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON(identity), RegisteredRevision: 2,
	}).Error; err != nil {
		t.Fatalf("register token asset: %v", err)
	}
	return tokenID
}

// TestAdmittedSPLAssetIsKeyedByItsMint is the whole point of the SPL binding.
//
// The stored canonical asset_key is "solana:<program>:<mint>", but a node's
// token balance names a MINT and never a program, so that is what the decoder
// looks up. Returning the asset key here would fail in complete silence: the
// snapshot would load, the decoder would build, and every transfer of an
// admitted token would produce no event, no effect and no ledger row. The
// decode below is what makes this test refuse to pass on the wrong key.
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

	// And the decoder built from that snapshot actually sees a transfer of it.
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
		// No lamports move and no fee is charged, so an SPL event is the only
		// thing this transaction can produce.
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
	// The credit goes to the token account's OWNER. A deposit wallet is an
	// ed25519 pubkey and never equals its associated token account, so crediting
	// the token account would produce an effect no deposit predicate can match.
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

// TestUnadmittedSPLMintIsInvisible is the other half of the guarantee: the
// identical transfer of a mint nobody admitted produces no canonical value.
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

// TestLoaderFailsClosedOnStandardsTheDecoderCannotSee proves the snapshot is
// refused rather than silently shortened. An asset the decoder cannot parse is
// money the ledger never records, so the whole chain must refuse to start.
//
// Token-2022 is the interesting case and is deliberately NOT bound: its
// confidential-transfer extension moves balances that preTokenBalances /
// postTokenBalances do not report, which this decoder would read as no movement
// at all.
func TestLoaderFailsClosedOnStandardsTheDecoderCannotSee(t *testing.T) {
	for _, test := range []struct {
		name     string
		standard models.AssetStandard
		build    func(t *testing.T) (assetKey string, identity json.RawMessage, decimals int)
	}{
		{
			name: "Token-2022 mint", standard: models.AssetStandardSolanaToken2022,
			build: func(t *testing.T) (string, json.RawMessage, int) {
				identity, err := assetidentity.NewSolanaFungible(
					string(assetidentity.SolanaToken2022Program),
					solanago.NewWallet().PublicKey().String())
				if err != nil {
					t.Fatal(err)
				}
				return identity.Key().String(), identity.IdentityJSON(), 6
			},
		},
		{
			// An ERC-20 asset on a Solana network: a real misconfiguration, and
			// one the Solana decoder has no way to parse.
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

// TestSPLBindingRefusesANonCanonicalStoredIdentity proves the binding validates
// the round trip instead of trusting the stored string. Every case here is a row
// that would key the decoder on something no node ever reports, and the failure
// mode of accepting one is silence, not an error.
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
			// The mint alone as the asset key: the spelling the decoder wants,
			// stored where the program-qualified identity belongs.
			name: "asset key is the bare mint", assetKey: mint,
			identity: canonical.IdentityJSON(),
		},
		{
			name:     "asset key names a different mint",
			assetKey: "solana:" + string(assetidentity.SolanaOriginalTokenProgram) + ":" + solanago.NewWallet().PublicKey().String(),
			identity: canonical.IdentityJSON(),
		},
		{
			// The SPL standard with the Token-2022 program inside the identity.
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
			// Assert WHICH failure: "some error" would also pass on a typo in the
			// fixture, and this test would then prove nothing.
			if !strings.Contains(err.Error(), "identity is not canonical") {
				t.Fatalf("error = %v, want the binding's identity rejection", err)
			}
		})
	}
}
