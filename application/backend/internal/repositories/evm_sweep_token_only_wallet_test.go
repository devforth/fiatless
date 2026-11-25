package repositories_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A wallet opened for the token alone: the real decoder and writer leave its top-up's ETH with no wallet named.
func TestATokenOnlyEVMWalletSweepsItsTokenOnItsTopUp(t *testing.T) {
	t.Parallel()
	for _, tokenOnly := range []bool{true, false} {
		name := "also requested ETH"
		if tokenOnly {
			name = "token only"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newTwoLegSigningFixture(t)
			// The seed's ETH is a stranger's for this wallet: it names no wallet and no sweep links it.
			testutil.WithTriggersDisabled(t, fixture.db, "chain_effects", func(tx *gorm.DB) {
				if err := tx.Exec(`UPDATE chain_effects SET wallet_id = NULL WHERE chain_asset_id = ? AND wallet_id = ?`,
					fixture.asset.NativeAssetID, *fixture.wallet.WalletID).Error; err != nil {
					t.Fatal(err)
				}
			})
			if tokenOnly {
				testutil.WithTriggersDisabled(t, fixture.db, "deposit_wallet_requested_assets", func(tx *gorm.DB) {
					if err := tx.Exec(`DELETE FROM deposit_wallet_requested_assets
						WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
						fixture.wallet.ID, fixture.asset.NativeAssetID).Error; err != nil {
						t.Fatal(err)
					}
				})
			}
			contract := erc20SweepTokenContract(t, fixture)
			revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
			legs := erc20SweepPlanLegs(t, fixture)
			source := strings.ToLower(*fixture.wallet.Address)
			createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)

			topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
			writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
				TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
				BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
				From: sweepTreasuryAddress, To: &source,
				ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
				FeeAtomic:   erc20SweepTopUpFeeAtomic, Input: "0x", Succeeded: true,
			})
			settleSweepLeg(t, fixture, "gas top-up", fixture.block.Position)
			named := sweepScalar(t, fixture.db, `
				SELECT count(*) FROM chain_effects
				 WHERE chain_asset_id = ? AND lower(address) = ? AND amount > 0 AND wallet_id IS NOT NULL`,
				fixture.asset.NativeAssetID, source)
			if want := map[bool]int64{true: 0, false: 1}[tokenOnly]; named != want {
				t.Fatalf("%d top-up credits name the wallet, want %d, or this is not the case it names", named, want)
			}

			tokenBlock := advanceERC20FreshnessReference(t, fixture.erc20ObservationFixture, 1)
			node := &fakeERC20BalanceNode{
				chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
				nativeBalance: new(big.Int).Set(legs[0].ValueAtomic.Coefficient()),
			}
			var transfer *evmsweep.PreparedSweepAttempt
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				planning, err := evmsweep.NewStore(runtime, sweepPolicySet(t, fixture.asset))
				if err != nil {
					t.Fatal(err)
				}
				executions, err := evmsweep.NewExecutionStore(runtime, sweepPolicySet(t, fixture.asset), fixture.resolver)
				if err != nil {
					t.Fatal(err)
				}
				observed, _, err := planning.ObserveERC20Balances(t.Context(), fixture.item.ID,
					erc20ObservationNetwork(t, fixture.erc20ObservationFixture, "token-only-rpc", node))
				if err != nil {
					t.Fatalf("re-observe after the top-up: %v", err)
				}
				if observed.ConfirmedEffectsNativeBalanceAtomic.Coefficient().Cmp(legs[0].ValueAtomic.Coefficient()) != 0 {
					t.Fatalf("the re-observation counts %s wei at the deposit, want the %s top-up the ledger owns",
						observed.ConfirmedEffectsNativeBalanceAtomic.String(), legs[0].ValueAtomic.String())
				}
				lease, err := executions.ClaimPreparation(t.Context(), "token-only-worker", time.Minute,
					[]uuid.UUID{fixture.asset.BlockchainID})
				if err != nil || lease.Kind != "token_transfer" {
					t.Fatalf("claim the token leg: %+v %v", lease, err)
				}
				transfer, err = executions.PrepareSignedAttempt(
					t.Context(), *lease, liveSweepNonceObservation(t, fixture, *lease),
				)
				if err != nil {
					t.Fatalf("sign the token leg after its top-up landed: %v", err)
				}
				if err := executions.BroadcastInitial(
					t.Context(), *transfer, 30*time.Second, time.Second,
					func(context.Context, []byte) (string, error) { return transfer.TxHash, nil },
				); err != nil {
					t.Fatalf("broadcast the token leg: %v", err)
				}
			})

			// The token leg's gas comes out of the top-up, and its fee at the deposit names no wallet either.
			tokenAmount, contractTo := erc20SweepTokenAmount(t, fixture), contract
			writeSweepCanonicalEVMTransaction(t, fixture, tokenBlock, revision, contract, chainevm.Observation{
				TxHash: transfer.TxHash, BlockHash: *tokenBlock.BlockHash,
				BlockNumber: uint64(tokenBlock.Position), TransactionIndex: 1,
				From: source, To: &contractTo, ValueAtomic: "0",
				FeeAtomic: erc20SweepTokenFeeAtomic, Input: "0x", Succeeded: true,
				Logs: []chainevm.LogObservation{{
					ContractAddress: contract, LogIndex: 0,
					Topics: []string{
						chainevm.ERC20TransferTopic,
						evmConvergenceAddressTopic(source),
						evmConvergenceAddressTopic(sweepTreasuryAddress),
					},
					Data: erc20SweepUint256(tokenAmount),
				}},
			})
			settleSweepLeg(t, fixture, "token transfer", tokenBlock.Position)
			if got := sweepScalar(t, fixture.db, `
				SELECT count(*) FROM evm_sweep_leg_executions WHERE evm_sweep_item_id = ? AND status = 'settled'`,
				fixture.item.ID); got != 2 {
				t.Fatalf("%d legs settled, want the top-up and the token transfer", got)
			}
			if got := sweepScalar(t, fixture.db, `
				SELECT count(*) FROM evm_sweep_fee_reservations
				 WHERE evm_sweep_item_id = ? AND status = 'consumed' AND settlement_posting_id IS NOT NULL`,
				fixture.item.ID); got != 1 {
				t.Fatal("the shared fee hold was not consumed against its posting")
			}
			// The treasury's token credit posts on the drain after its link; the ledger then moves only the fees.
			confirmSweepChain(t, fixture, tokenBlock.Position)
			assertSweepPostingsNet(t, fixture, topUp.TxHash, transfer.TxHash, tokenAmount)
		})
	}
}
