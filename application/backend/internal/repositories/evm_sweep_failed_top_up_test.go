package repositories_test

import (
	"errors"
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

// A gas top-up that reverts on chain ends its plan: fee F charged, principal 0, the rest of the hold back, lanes free.
func TestAFailedGasTopUpChargesItsFeeAndFreesTheHoldAndTheLanes(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	contract := erc20SweepTokenContract(t, fixture)
	revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
	legs := erc20SweepPlanLegs(t, fixture)
	source := strings.ToLower(*fixture.wallet.Address)

	topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
	if got := sweepLanes(t, fixture); got != 2 {
		t.Fatalf("%d address lanes held while the top-up is in flight, want the treasury's and the source's", got)
	}
	writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
		TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
		BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
		From: sweepTreasuryAddress, To: &source,
		ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
		FeeAtomic:   erc20SweepTopUpFeeAtomic, Input: "0x", Succeeded: false,
	})
	settleSweepLeg(t, fixture, "failed gas top-up", fixture.block.Position)

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND kind = 'gas_top_up' AND status = 'operator_attention'
		   AND attention_reason_code = 'protocol_execution_failed'`, fixture.item.ID); got != 1 {
		t.Fatal("the reverted top-up was not parked as failed")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND kind = 'token_transfer'`, fixture.item.ID); got != 0 {
		t.Fatal("a token leg exists for a plan whose top-up never delivered gas")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		 WHERE reservation.evm_sweep_item_id = ?
		   AND reservation.status = 'released'
		   AND reservation.release_reason_code = 'gas_top_up_failed'
		   AND item.status = 'skipped' AND item.skip_reason_code = 'gas_top_up_failed'`,
		fixture.item.ID); got != 1 {
		t.Fatal("the hold was not released, or the item not skipped, for the failed top-up")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_project_asset_holds WHERE owner_id = ?`, fixture.item.ID); got != 0 {
		t.Fatal("the failed plan still holds the project's balance")
	}
	if got := sweepLanes(t, fixture); got != 0 {
		t.Fatalf("%d address lanes still held; a withdrawal from the treasury would wait forever", got)
	}

	// Fee F, charged once, against the exact posting; principal 0.
	fee := new(big.Rat).SetFrac(big.NewInt(21_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	var settled struct {
		Count   int64  `gorm:"column:settlements"`
		Charged string `gorm:"column:charged"`
	}
	if err := fixture.db.Raw(`
		SELECT count(*) AS settlements, COALESCE(sum(settlement.amount), 0)::text AS charged
		  FROM evm_sweep_fee_settlements AS settlement
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = settlement.fee_reservation_id
		  JOIN project_asset_postings AS posting
		    ON posting.id = settlement.project_asset_posting_id
		   AND posting.amount = settlement.amount
		   AND posting.role = 'network_fee' AND posting.direction = 'debit'
		 WHERE reservation.evm_sweep_item_id = ?`, fixture.item.ID).Scan(&settled).Error; err != nil {
		t.Fatal(err)
	}
	charged, ok := new(big.Rat).SetString(settled.Charged)
	if settled.Count != 1 || !ok || charged.Cmp(fee) != 0 {
		t.Fatalf("fee settlements = %d charging %s, want one of %s", settled.Count, settled.Charged, fee.RatString())
	}
	var postings []struct {
		Role      string `gorm:"column:role"`
		Direction string `gorm:"column:direction"`
		Amount    string `gorm:"column:amount"`
	}
	if err := fixture.db.Raw(`
		SELECT posting.role, posting.direction, posting.amount::text AS amount
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.tx_hash = ?`, topUp.TxHash).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 || postings[0].Role != "network_fee" || postings[0].Direction != "debit" {
		t.Fatalf("the failed top-up posted %+v, want only its network fee", postings)
	}
	if posted, ok := new(big.Rat).SetString(postings[0].Amount); !ok || posted.Cmp(fee) != 0 {
		t.Fatalf("the failed top-up's fee posted as %s, want %s", postings[0].Amount, fee.RatString())
	}

	if _, err := fixture.store.ClaimPreparation(
		t.Context(), "erc20-settlement-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPreparation) {
		t.Fatalf("ClaimPreparation() after the failed top-up = %v, want ErrNoPreparation", err)
	}
}

// Before the top-up failed on chain there is no proof, whatever the item claims.
func TestAnItemIsSkippedForAFailedTopUpOnlyOnceItFailed(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	broadcastNextSweepLeg(t, fixture, "gas_top_up")

	err := fixture.db.Exec(`
		UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'gas_top_up_failed',
		       updated_at = clock_timestamp()
		 WHERE id = ?`, fixture.item.ID).Error
	testutil.RequireRefusal(t, err, "55000", "may only be skipped once",
		"skip an item whose top-up is still in flight")
}

// Parks the top-up as settlement does for a failed one, but without the mined transaction that spends its nonce.
const parkTopUpAsFailed = `
	UPDATE evm_sweep_leg_executions
	   SET status = 'operator_attention', attention_reason_code = 'protocol_execution_failed',
	       attention_requested_at = now(), updated_at = now()
	 WHERE evm_sweep_item_id = ? AND kind = 'gas_top_up'`

// A top-up parked with the failure code but whose nonce no mined transaction spent could still land.
func TestAParkedTopUpWhoseNonceWasNotSpentKeepsItsHold(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	broadcastNextSweepLeg(t, fixture, "gas_top_up")

	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		for _, statement := range []string{parkTopUpAsFailed, `
			UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'gas_top_up_failed',
			       updated_at = now()
			 WHERE id = ?`, `
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released', release_reason_code = 'gas_top_up_failed',
			       released_by = 'failed-top-up-test', terminal_at = now(), updated_at = now()
			 WHERE evm_sweep_item_id = ?`,
		} {
			if err := tx.Exec(statement, fixture.item.ID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	testutil.RequireRefusal(t, err, "23514", "must change atomically before signing",
		"release a hold beside an unspent top-up nonce")
}

// The skip names the proof that justified it; another reason would launder the failed top-up's evidence.
func TestAFailedTopUpSkipCarriesItsOwnReason(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	broadcastNextSweepLeg(t, fixture, "gas_top_up")

	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(parkTopUpAsFailed, fixture.item.ID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE evm_sweep_items SET status = 'skipped',
			       skip_reason_code = 'preparation_attempts_exhausted', updated_at = now()
			 WHERE id = ?`, fixture.item.ID).Error
	})
	testutil.RequireRefusal(t, err, "23514", "requires the gas_top_up_failed reason code",
		"skip a failed top-up's item under another reason")
}

func sweepLanes(t *testing.T, fixture twoLegSigningFixture) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND owner_kind = 'sweep' AND owner_id = ?`,
		fixture.asset.BlockchainID, fixture.item.ID)
}
