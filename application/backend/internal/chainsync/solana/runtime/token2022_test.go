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
	solanaassets "fiatless/internal/chainsync/solana/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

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

// publishRevisionWithTokens writes one superseding allowlist revision holding
// the native asset plus every token given, and registers each token's immutable
// chain_assets row against it.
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
		AssetCount: len(entries), ContentHash: hex.EncodeToString(sum[:]),
		CreatedBy: "token-2022-quarantine-test", ActivatedAt: now,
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

// TestAToken2022AssetIsQuarantinedWithoutTakingTheChainDown.
//
// Token-2022's confidential-transfer extension moves balances that
// pre/postTokenBalances do not report, so this decoder must not decode it. The
// loader used to say so by refusing the ENTIRE revision, which is a much larger
// statement than the evidence supports: one inert asset — admission leaves it
// pending with deposit and withdraw disabled — took SOL and every admitted SPL
// token on the network offline with it, and the runtime would not boot at all.
//
// The sibling SPL mint here is the whole point. It proves the rest of the
// snapshot survives the quarantine rather than the loader having simply stopped
// checking.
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
	// The sibling loaded.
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
	// The quarantined one did not.
	if _, decoded := snapshot.Tokens[extendedMint]; decoded {
		t.Fatalf("Token-2022 mint %s is in the decoder's allowlist", extendedMint)
	}
	if _, decoded := snapshot.Tokens[extended.assetKey]; decoded {
		t.Fatalf("Token-2022 asset key %s is in the decoder's allowlist", extended.assetKey)
	}

	// And the exclusion is answerable, which is what separates a quarantine from
	// an asset the revision never listed. Both look identical in Tokens.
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

	// The decoder built from the snapshot decodes the sibling and stays silent
	// about the quarantined mint — silent being correct here only because the
	// snapshot said out loud that it would be.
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
