package evmsweep

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
)

// Round 24 (DL-3, SOL-15): a stranger opens a second token account the deposit wallet owns and pays it one token.
// Ingestion credits the wallet, so its ledger stands above its associated account, the one the sweep reads and moves.
func TestATokenPaidOutsideTheWalletsTokenAccountLeavesItsSweepToRun(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// Everything the wallet's token accounts of the mint hold, atomic; zero is its associated account alone.
		held int64
		want error
	}{
		{"its other account holds the rest", 26_000_000, nil},
		{"nothing holds the rest", 0, ErrSolanaBalanceBehindLedger},
		{"its accounts hold one unit less than the ledger", 25_999_999, ErrSolanaBalanceBehindLedger},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSolanaSweepFixture(t, models.AssetStandardSolanaSPL, true)
			if credited := strangersCredit(t, fixture); credited != "1" {
				t.Fatalf("premise: ingestion credits the wallet %q for a token account it owns", credited)
			}
			fixture.creditDeposit(t, fixture.tokenAsset, "1")
			if test.held > 0 {
				fixture.node.held = map[string]*big.Int{
					fixture.deposit.address + "|" + solanaSweepFixtureMint: big.NewInt(test.held)}
			}
			err := fixture.reserveUntilError(t)
			holds := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations
				WHERE blockchain_id = ? AND status = 'active'`, fixture.blockchainID)
			if test.want != nil {
				if !errors.Is(err, test.want) || holds != 0 {
					t.Fatalf("reservation %v with %d fee holds, want %v and none", err, holds, test.want)
				}
				return
			}
			if err != nil || holds != 1 {
				t.Fatalf("the associated account's 25 tokens were not swept: %v (fee holds %d)", err, holds)
			}
			if amount := fixture.text(t, `SELECT token_amount_atomic::text FROM evm_sweep_erc20_plans
				WHERE blockchain_id = ?`, fixture.blockchainID); amount != "25000000" {
				t.Fatalf("the plan sweeps %s, want what the associated account holds, 25000000", amount)
			}
		})
	}
}

// What the real decoder credits the deposit wallet for a stranger's token in a fresh account the wallet owns.
func strangersCredit(t *testing.T, fixture *solanaSweepFixture) string {
	t.Helper()
	ata, err := solanaoutbound.AssociatedTokenAccount(fixture.deposit.address, solanaSweepFixtureMint)
	if err != nil {
		t.Fatal(err)
	}
	stranger, strangerATA := solana.NewWallet().PublicKey().String(), solana.NewWallet().PublicKey().String()
	other := solana.NewWallet().PublicKey().String()
	if other == ata {
		t.Fatal("the other account must not be the associated one")
	}
	decoder, err := chainsolana.NewDecoder(
		chainsolana.Asset{ChainAssetID: fixture.nativeAsset, Decimals: 9},
		map[string]chainsolana.Asset{solanaSweepFixtureMint: {ChainAssetID: fixture.tokenAsset, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	owner, payer := fixture.deposit.address, stranger
	decoded, err := decoder.Decode(chainsolana.Observation{
		Signature: "0x" + strings.Repeat("c4", 64), BlockHash: "0x" + strings.Repeat("c5", 32), Slot: 77,
		AccountKeys:  []string{stranger, strangerATA, other},
		PreBalances:  []uint64{1_000_000_000, 2_039_280, 0},
		PostBalances: []uint64{997_955_720, 2_039_280, 2_039_280},
		FeeLamports:  5000, Succeeded: true,
		PreTokenBalances: []chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: solanaSweepFixtureMint, Owner: &payer, RawAmount: "5000000", Decimals: 6},
		},
		PostTokenBalances: []chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: solanaSweepFixtureMint, Owner: &payer, RawAmount: "4000000", Decimals: 6},
			{AccountIndex: 2, Mint: solanaSweepFixtureMint, Owner: &owner, RawAmount: "1000000", Decimals: 6},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address == fixture.deposit.address && effect.ChainAssetID == fixture.tokenAsset {
				return effect.Amount.String()
			}
		}
	}
	return ""
}
