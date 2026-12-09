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
	solanaassets "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type admittedToken struct {
	assetKey string
	standard models.AssetStandard
	identity json.RawMessage
	decimals int
	assetID  uuid.UUID
}

func publishRevisionWithTokens(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, tokens ...*admittedToken,
) {
	t.Helper()
	nativeID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var native models.CanonicalAsset
	if err := db.First(&native, "id = ?", nativeID).Error; err != nil {
		t.Fatalf("load provisioned native asset: %v", err)
	}
	entries := []manifestEntry{{
		AssetID: nativeID, AssetKey: "native",
		Standard:    string(models.AssetStandardNative),
		AmountModel: string(ledger.AmountModelAtomicInteger),
		Decimals:    *native.Decimals, Identity: json.RawMessage(native.Identity),
	}}
	for _, token := range tokens {
		token.assetID = provisioning.DeriveCanonicalAssetID(blockchainID, token.assetKey)
		entries = append(entries, manifestEntry{
			AssetID: token.assetID, AssetKey: token.assetKey,
			Standard:    string(token.standard),
			AmountModel: string(ledger.AmountModelAtomicInteger),
			Decimals:    token.decimals, Identity: token.identity,
		})
	}
	manifest, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	now := time.Now().UTC()
	if err := db.Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 2, Manifest: datatypes.JSON(manifest),
		ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy:   "token-2022-quarantine-test", ActivatedAt: now,
		CreatedAt: now.Add(-time.Second),
	}).Error; err != nil {
		t.Fatalf("publish superseding revision: %v", err)
	}
	for _, token := range tokens {
		decimals := token.decimals
		if err := db.Create(&models.CanonicalAsset{
			ID: token.assetID, CoinID: native.CoinID, BlockchainID: blockchainID,
			AssetKey: token.assetKey, Standard: token.standard,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON(token.identity), RegisteredRevision: 2,
			State: models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
		}).Error; err != nil {
			t.Fatalf("register %s asset: %v", token.standard, err)
		}
	}
}

func solanaToken(t *testing.T, program assetidentity.SolanaTokenProgram, decimals int) (
	*admittedToken, string,
) {
	t.Helper()
	mint := solanago.NewWallet().PublicKey().String()
	identity, err := assetidentity.NewSolanaFungible(string(program), mint)
	if err != nil {
		t.Fatalf("canonical %s identity: %v", program, err)
	}
	return &admittedToken{
		assetKey: identity.Key().String(),
		standard: models.AssetStandard(identity.Standard().String()),
		identity: identity.IdentityJSON(), decimals: decimals,
	}, mint
}

// The sibling SPL mint proves the rest of the snapshot survives, not that checking stopped.
func TestAToken2022AssetIsQuarantinedWithoutTakingTheChainDown(t *testing.T) {
	db, blockchainID := provisionedSolanaNetwork(t)
	spl, splMint := solanaToken(t, assetidentity.SolanaOriginalTokenProgram, 6)
	extended, extendedMint := solanaToken(t, assetidentity.SolanaToken2022Program, 9)
	if extended.standard != models.AssetStandardSolanaToken2022 {
		t.Fatalf("fixture standard = %s, want the Token-2022 standard", extended.standard)
	}
	publishRevisionWithTokens(t, db, blockchainID, spl, extended)

	snapshot, err := solanaassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("a Token-2022 asset still refuses the whole snapshot: %v", err)
	}
	if snapshot.Revision != 2 {
		t.Fatalf("snapshot revision = %d, want the superseding revision", snapshot.Revision)
	}
	admitted, ok := snapshot.Tokens[splMint]
	if !ok {
		t.Fatalf("the SPL sibling %s is missing from %v", splMint, snapshot.Tokens)
	}
	if admitted.ChainAssetID != spl.assetID || admitted.Decimals != 6 {
		t.Fatalf("SPL sibling = %#v", admitted)
	}
	if snapshot.Native.ChainAssetID == uuid.Nil {
		t.Fatal("the native asset did not survive the quarantine")
	}
	if _, decoded := snapshot.Tokens[extendedMint]; decoded {
		t.Fatalf("Token-2022 mint %s is in the decoder's allowlist", extendedMint)
	}
	if _, decoded := snapshot.Tokens[extended.assetKey]; decoded {
		t.Fatalf("Token-2022 asset key %s is in the decoder's allowlist", extended.assetKey)
	}

	if len(snapshot.Excluded) != 1 {
		t.Fatalf("excluded = %#v, want exactly the Token-2022 asset", snapshot.Excluded)
	}
	excluded := snapshot.Excluded[0]
	if excluded.ChainAssetID != extended.assetID ||
		excluded.AssetKey != extended.assetKey ||
		excluded.Standard != models.AssetStandardSolanaToken2022 ||
		excluded.Reason != solanaassets.Token2022ExcludeReason {
		t.Fatalf("excluded asset = %#v", excluded)
	}

	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatalf("build decoder from a quarantined snapshot: %v", err)
	}
	splOwner := solanago.NewWallet().PublicKey().String()
	extendedOwner := solanago.NewWallet().PublicKey().String()
	decoded, err := decoder.Decode(chainsolana.Observation{
		Signature: "0x" + strings.Repeat("e5", 64),
		BlockHash: "0x" + strings.Repeat("f6", 32),
		Slot:      202, Succeeded: true,
		AccountKeys: []string{
			solanago.NewWallet().PublicKey().String(),
			solanago.NewWallet().PublicKey().String(),
			solanago.NewWallet().PublicKey().String(),
		},
		PreBalances:  []uint64{1_000, 2_039_280, 2_039_280},
		PostBalances: []uint64{1_000, 2_039_280, 2_039_280},
		PostTokenBalances: []chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: splMint, Owner: &splOwner,
				RawAmount: "1500000", Decimals: 6},
			{AccountIndex: 2, Mint: extendedMint, Owner: &extendedOwner,
				RawAmount: "2500000000", Decimals: 9},
		},
	})
	if err != nil {
		t.Fatalf("decode alongside a quarantined mint: %v", err)
	}
	if len(decoded.Events) != 1 {
		t.Fatalf("events = %#v, want only the SPL sibling's transfer", decoded.Events)
	}
	if decoded.Events[0].Effects[0].ChainAssetID != spl.assetID {
		t.Fatalf("decoded event = %#v, want the SPL sibling", decoded.Events[0])
	}
}
