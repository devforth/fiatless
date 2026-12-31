package evmoutbound

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A payout the chain failed, whose block a reorg then took: its bytes may land again and pay.
func failedPayoutReorgedOut(t *testing.T) (preparationFixture, *types.Transaction, canonicalSettlementFixture) {
	t.Helper()
	fixture, _, signed, landing := settledPayoutReorgedOut(t, false)
	if err := fixture.db.First(&landing.block, "blockchain_id = ? AND position = 1", fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	seedCanonicalReorgCheckpoint(t, landing)
	return fixture, signed, landing
}

// The failed payout's bytes in a new block, not confirmed yet; this time they pay.
func landAgainPaying(t *testing.T, landing canonicalSettlementFixture) {
	t.Helper()
	db := landing.broadcast.db
	checkpointID := seedCanonicalReorgCheckpoint(t, landing)
	reincludeCanonicalOutbound(t, landing, checkpointID, landing.block.Position+1, "0x"+strings.Repeat("e", 64))
	testutil.WithTriggersDisabled(t, db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET succeeded = true WHERE id = ?`, landing.transaction.ID)
	})
}

func requireRepeatWaits(t *testing.T, fixture preparationFixture, repeat uuid.UUID, stage string) {
	t.Helper()
	execution, err := fixture.store.ClaimForNetworks(t.Context(), "repeat-worker", time.Minute,
		[]uuid.UUID{fixture.blockchainID})
	if execution != nil || !errors.Is(err, ErrNoWithdrawal) {
		t.Errorf("%s: the lane claimed the repeat (%v), now %s; want it left queued for a person", stage, err,
			payoutState(t, fixture, repeat))
		return
	}
	if got := apiWaitingReason(t, fixture.db, fixture.blockchainID, repeat); got != "needs_operator" {
		t.Errorf("%s: the merchant reads waiting_reason %q, want needs_operator", stage, got)
	}
}

func requireClaims(t *testing.T, fixture preparationFixture, want uuid.UUID) {
	t.Helper()
	execution, err := fixture.store.ClaimForNetworks(t.Context(), "repeat-worker", time.Minute,
		[]uuid.UUID{fixture.blockchainID})
	if err != nil || execution.Lease.WithdrawalID != want {
		t.Fatalf("claim = %+v, %v; want payout %s", execution, err, want)
	}
}

// The merchant repeats a failed payout (a new payout, the same asset, amount and address) while the first one's own
// signed bytes may still land: the repeat waits for a person.
func TestARepeatOfAFailedPayoutWhoseBytesMayLandAgainWaits(t *testing.T) {
	t.Parallel()
	t.Run("a reorg took the failed payout's block", func(t *testing.T) {
		t.Parallel()
		fixture, _, _ := failedPayoutReorgedOut(t)
		repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		requireRepeatWaits(t, fixture, repeat, "off chain")
	})
	t.Run("it landed again and is not confirmed", func(t *testing.T) {
		t.Parallel()
		fixture, _, landing := failedPayoutReorgedOut(t)
		landAgainPaying(t, landing)
		repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		requireRepeatWaits(t, fixture, repeat, "landed again, unconfirmed")
		var refusal *ops.DoorRefusal
		if _, err := ops.ReleaseRepeatedPayout(t.Context(), fixture.db, releaseDoor(t, fixture.db, repeat, "another debt")); !errors.As(err, &refusal) ||
			refusal.Code != ops.RepeatedPayoutEarlierMayLand {
			t.Errorf("Send anyway answered %v while the first one confirms, want %s", err, ops.RepeatedPayoutEarlierMayLand)
		}
	})
	t.Run("a reorg took the proof it was failed on", func(t *testing.T) {
		t.Parallel()
		fixture, prepared, signed := evictedPayoutFixture(t)
		db := fixture.db
		confirmPayoutChain(t, db, fixture.blockchainID, 1, testReorgDepth)
		reconcilePayouts(t, fixture, consumedNonceNode(signed), 2)
		sinkProofs(t, db, fixture.blockchainID)
		if _, err := opstest.Fail(t, db, prepared.WithdrawalID); err != nil {
			t.Fatal(err)
		}
		testutil.WithTriggersDisabled(t, db, "chain_blocks", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE chain_blocks SET status = 'orphaned'
				WHERE blockchain_id = ? AND position > 0`, fixture.blockchainID)
		})
		repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		requireRepeatWaits(t, fixture, repeat, "its nonce is free again")
	})
}

// The failed payout's bytes land again and pay, a token that keeps a part of each transfer paying short: the repeat waits
// for a person, whose Send anyway frees it.
func TestARepeatOfAFailedPayoutThatPaidAfterAllWaitsForAPerson(t *testing.T) {
	t.Parallel()
	for name, record := range map[string]func(*testing.T, *gorm.DB, uuid.UUID){
		"the whole amount": testutil.RecordPayoutTransfer,
		"the token kept 1 percent": func(t *testing.T, db *gorm.DB, landed uuid.UUID) {
			testutil.RecordShortPayoutTransfer(t, db, landed, "1.2375")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture, _, landing := failedPayoutReorgedOut(t)
			db := fixture.db
			repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			landAgainPaying(t, landing)
			record(t, db, landing.transaction.ID)
			confirmReincluded(t, landing)
			requireRepeatWaits(t, fixture, repeat, "the first one paid")
			if _, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt")); err != nil {
				t.Fatalf("Send anyway: %v", err)
			}
			requireClaims(t, fixture, repeat)
		})
	}
}

// A payout confirmed on a payment by hand whose own bytes landed too, until a second reorg took them: Send anyway is
// refused while they may land again, and offered once another transaction holds their nonce.
func TestSendAnywayWaitsWhileAConfirmedPayoutsOwnBytesMayLandAgain(t *testing.T) {
	t.Parallel()
	r := endedOnANonceProof()["paid by another transaction"](t)
	fixture, db := r.fixture, r.fixture.db
	rollBackAbove(t, fixture, r.kept, 9)
	own := testutil.RecordPaymentByHand(t, db, r.first.WithdrawalID, r.first.TxHash, 10, 21_000, 0)
	testutil.TreasuryWallet(t, db, fixture.blockchainID)
	testutil.NameOutflow(t, db, r.first.WithdrawalID, own)
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	requireRepeatWaits(t, fixture, repeat, "both stand")
	reorgOutPayout(t, db, fixture.blockchainID, r.first.TxHash)
	var refusal *ops.DoorRefusal
	if _, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt")); !errors.As(err, &refusal) ||
		refusal.Code != ops.RepeatedPayoutEarlierMayLand {
		t.Errorf("Send anyway answered %v while the first one's bytes may land, want %s", err, ops.RepeatedPayoutEarlierMayLand)
	}
	requireRepeatWaits(t, fixture, repeat, "its own bytes may land again")
	r.prove(t, 2)
	if _, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt")); err != nil {
		t.Fatalf("Send anyway once another transaction holds the nonce: %v", err)
	}
	requireClaims(t, fixture, repeat)
}

// A payout confirmed on a payment by hand, and one reorg takes that payment with the proof that the payout's own bytes are
// dead: Send anyway is refused while they may land, and offered once another transaction holds their nonce.
func TestSendAnywayWaitsWhileAReorgTookThePaymentByHand(t *testing.T) {
	t.Parallel()
	r := endedOnANonceProof()["paid by another transaction"](t)
	fixture, db := r.fixture, r.fixture.db
	byHand := "0x" + strings.Repeat("ab", 32)
	testutil.TreasuryWallet(t, db, fixture.blockchainID)
	var payment uuid.UUID
	if err := db.Raw(`SELECT chain_transaction_id FROM withdrawals WHERE id = ?`, r.first.WithdrawalID).Row().Scan(&payment); err != nil {
		t.Fatal(err)
	}
	testutil.NameOutflow(t, db, r.first.WithdrawalID, payment)
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	reorgOutPayout(t, db, fixture.blockchainID, byHand)
	rollBackAbove(t, fixture, r.kept, 9)
	var refusal *ops.DoorRefusal
	if _, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt")); !errors.As(err, &refusal) ||
		refusal.Code != ops.RepeatedPayoutEarlierMayLand {
		t.Errorf("Send anyway answered %v while the first one's bytes may land, want %s", err, ops.RepeatedPayoutEarlierMayLand)
	}
	requireRepeatWaits(t, fixture, repeat, "a reorg took the payment by hand")
	r.prove(t, 2)
	if _, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt")); err != nil {
		t.Fatalf("Send anyway once another transaction holds the nonce: %v", err)
	}
	requireClaims(t, fixture, repeat)
}

// The other side: once the first can land no more, or for another debt, no person is asked.
func TestARepeatOfADeadPayoutIsSent(t *testing.T) {
	t.Parallel()
	t.Run("the chain failed it and holds it", func(t *testing.T) {
		t.Parallel()
		fixture, prepared, _ := evictedPayoutFixture(t)
		settleLandedPayout(t, fixture, prepared, false)
		requireClaims(t, fixture, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25"))
	})
	t.Run("another transaction holds its nonce, deep", func(t *testing.T) {
		t.Parallel()
		fixture, prepared, signed := evictedPayoutFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		reconcilePayouts(t, fixture, consumedNonceNode(signed), 2)
		sinkProofs(t, fixture.db, fixture.blockchainID)
		if _, err := opstest.Fail(t, fixture.db, prepared.WithdrawalID); err != nil {
			t.Fatal(err)
		}
		requireClaims(t, fixture, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25"))
	})
	t.Run("another amount", func(t *testing.T) {
		t.Parallel()
		fixture, _, _ := failedPayoutReorgedOut(t)
		requireClaims(t, fixture, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "2"))
	})
}

// The whole double payment: the first payout fails on chain, a reorg takes its block, the merchant's repeat is signed
// one nonce above and sent, then the first one's bytes land and pay, and the repeat lands too.
func TestTheCustomerIsPaidOnceWhenAFailedPayoutLandsAfterItsRepeat(t *testing.T) {
	t.Parallel()
	fixture, signed, landing := failedPayoutReorgedOut(t)
	db := fixture.db
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	// The node's nonce is the first payout's again. ProcessNext answers nil whether it sent or found nothing.
	sendQueued(t, fixture, signed.Nonce())
	t.Logf("the repeat: %s", payoutState(t, fixture, repeat))
	landAgainPaying(t, landing)
	confirmReincluded(t, landing)
	var sent []struct {
		Nonce  string `gorm:"column:nonce"`
		TxHash string `gorm:"column:tx_hash"`
	}
	if err := db.Raw(`
		SELECT allocation.nonce::text AS nonce, intent.tx_hash
		  FROM signed_transaction_intents AS intent
		  JOIN evm_nonce_allocations AS allocation ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawals AS payout ON payout.id = intent.withdrawal_id
		 ORDER BY allocation.nonce`).Scan(&sent).Error; err != nil {
		t.Fatal(err)
	}
	var landed string
	if err := db.Raw(`SELECT state || ' succeeded=' || succeeded FROM chain_transactions WHERE id = ?`,
		landing.transaction.ID).Row().Scan(&landed); err != nil {
		t.Fatal(err)
	}
	if landed != "confirmed succeeded=true" {
		t.Fatalf("premise: the first payout's transaction is %s", landed)
	}
	if len(sent) != 1 {
		t.Fatalf("the first payout paid the customer 1.25, and the repeat's transaction is out at its own nonce: %+v", sent)
	}
}

// A reorg took the transfer that paid the payout. The transfer can land again, so the payout waits.
func TestAnEVMPayoutARolledBackTransferPaidStillWaits(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	incident := seedOutflowIncident(t, fixture, storeDestination, "1.25", "1250000")
	claim := func() (*Execution, error) {
		return fixture.store.claimAllNetworks(t.Context(), "repeat-held-worker", time.Minute)
	}
	if execution, err := claim(); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("premise: claim = %+v, %v while the transfer stands", execution, err)
	}
	var transfer uuid.UUID
	if err := fixture.db.Raw(`SELECT chain_transaction_id FROM treasury_incidents WHERE id = ?`, incident).
		Row().Scan(&transfer); err != nil {
		t.Fatal(err)
	}
	// What the scanner's rewind writes of a transaction no payout or sweep of ours signed.
	testutil.MustExec(t, fixture.db, `UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = NULL, processed_position = NULL, scanner_stale = true,
		       reverted_at = clock_timestamp(), confirmation_calculated_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, transfer)
	testutil.MustExec(t, fixture.db, `UPDATE chain_events SET status = 'orphaned', finality = 'provisional',
		updated_at = clock_timestamp() WHERE chain_transaction_id = ?`, transfer)
	if execution, err := claim(); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("the lane claimed the payout (%v, %v) though the transfer that paid it can land again", execution != nil, err)
	}
}
