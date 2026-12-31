package schemarules

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A nonce a payout holds may be signed any moment, so holding one it is not proven dead, though it signed nothing yet.
func TestAPayoutThatHoldsANonceMayStillLandBeforeItSigns(t *testing.T) {
	t.Parallel()
	db, networks := seedEndingNetworks(t)
	evm := networks[0]
	for _, status := range []string{"allocated", "signed", "broadcast", "reconciliation_required", "replaced"} {
		var w *liveSend
		pastEndingTriggers(t, db, func(tx *gorm.DB) {
			w = evm.liveSend(t, tx, "payout", "queued")
			mustExec(t, tx, `DELETE FROM signed_transaction_intents WHERE withdrawal_id = ?`, w.id)
			mustExec(t, tx, `UPDATE evm_nonce_allocations SET status = @status, broadcast_at = NULL,
				signed_at = CASE WHEN @status <> 'allocated' THEN now() END WHERE withdrawal_id = @id`,
				map[string]any{"status": status, "id": w.id})
		})
		var dead bool
		if err := db.Raw(`SELECT payout_can_land_no_more(?)`, w.id).Scan(&dead).Error; err != nil || dead != (status == "replaced") {
			t.Errorf("a payout that signed nothing and holds a nonce %s: can land no more = %v (%v)", status, dead, err)
		}
	}
}

// A payment by hand ends a payout only once it is confirmed, and only by what left the treasury in the chain that stands.
func TestAPayoutIsPaidOnlyByAConfirmedPaymentOnTheChainThatStands(t *testing.T) {
	t.Parallel()
	db, networks := seedEndingNetworks(t)
	for _, n := range networks {
		t.Run(n.protocol, func(t *testing.T) {
			var w *liveSend
			var byHand uuid.UUID
			pastEndingTriggers(t, db, func(tx *gorm.DB) {
				w = n.liveSend(t, tx, "payout", "queued")
				byHand = n.landed(t, tx, n.hash(), n.treasury, w.destination)
			})
			w.forgetTheSend(t, db)
			for _, premise := range []struct {
				what, sql string
				paid      bool
			}{
				{"confirmed", ``, true},
				{"short of its depth", `UPDATE chain_transactions SET state = 'confirming', current_confirmation_count = 1,
					remaining_confirmation_count = 1, progress_percent = 50, confirmed_at = NULL WHERE id = @id`, false},
				{"whose debit stood in a block since replaced", `
					WITH old AS (
						INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
							event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
						SELECT gen_random_uuid(), blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
						       event_key || ':old', tx_id, event_kind, source, 'orphaned', 'provisional', allowlist_revision, event_time
						  FROM chain_events WHERE chain_transaction_id = @id RETURNING id)
					UPDATE chain_effects SET event_id = (SELECT id FROM old)
					 WHERE amount < 0 AND event_id IN (SELECT id FROM chain_events WHERE chain_transaction_id = @id)`, false},
			} {
				tx := db.Begin()
				if premise.sql != "" {
					for _, table := range []string{"chain_transactions", "chain_events", "chain_effects"} {
						mustExec(t, tx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`)
					}
					mustExec(t, tx, premise.sql, map[string]any{"id": byHand})
				}
				var paid bool
				if err := tx.Raw(`SELECT payout_is_paid_by(?, ?)`, w.id, byHand).Scan(&paid).Error; err != nil || paid != premise.paid {
					t.Errorf("a payment by hand %s: pays the payout = %v (%v), want %v", premise.what, paid, err, premise.paid)
				}
				tx.Rollback()
			}
		})
	}
}

// A payout paid by hand is confirmed on that payment once it holds nothing: with one of its holds kept, the money it no
// longer needs would stay held for good.
func TestAPayoutPaidByHandIsConfirmedOnlyOnceBothItsHoldsAreGone(t *testing.T) {
	t.Parallel()
	db, networks := seedEndingNetworks(t)
	runtime := testutil.RuntimeRoleDB(t, db)
	for _, n := range networks {
		for _, kept := range []string{"principal", "network_fee", ""} {
			t.Run(n.protocol+"/kept "+kept, func(t *testing.T) {
				var w *liveSend
				var byHand uuid.UUID
				hash := n.hash()
				pastEndingTriggers(t, db, func(tx *gorm.DB) {
					w = n.liveSend(t, tx, "payout", "broadcast")
					byHand = n.landed(t, tx, hash, n.treasury, w.destination)
					mustExec(t, tx, `
						UPDATE withdrawal_reservations SET status = 'released', release_reason_code = 'paid_by_another_transaction',
						       released_by = 'person', terminal_at = clock_timestamp()
						 WHERE withdrawal_id = ? AND purpose <> ?`, w.id, kept)
				})
				w.forgetTheSend(t, db)
				err := asRuntime(t, runtime, w.link("confirmed", byHand, hash)[0], fmt.Sprintf(`
					UPDATE withdrawals SET status = 'confirmed', chain_transaction_id = '%s', tx_hash = '%s',
					       completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = '%s'`, byHand, hash, w.id))
				if kept == "" {
					if err != nil {
						t.Fatalf("control: with nothing held: %v", err)
					}
					return
				}
				testutil.RequireRefusal(t, err, "23514", "payout_confirmed_is_debited", "confirmed with its "+kept+" still held")
			})
		}
	}
}

// Nobody knows yet how its transaction ended: the payout waits, and is not failed on it.
func TestAnUnknownOutcomeEndsNoPayoutAsFailed(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"broadcast", "confirming"}, func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
		testutil.RequireRefusal(t, asRuntime(t, runtime, w.fail("protocol_execution_failed")), "23514",
			"payout_failed_on_chain", "failed on chain while its outcome is unknown")
	})
}

// The withdrawal's own transaction, included and short of its depth, confirms no payout, sweep, top-up or return.
func TestNothingIsConfirmedOnATransactionShortOfItsDepth(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"broadcast"}, func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
		pastEndingTriggers(t, db, func(tx *gorm.DB) {
			w.own = w.landed(t, tx, w.ownHash, w.treasury, w.destination)
			mustExec(t, tx, `UPDATE chain_transactions SET state = 'confirming', current_confirmation_count = 1,
				remaining_confirmation_count = 1, progress_percent = 50, confirmed_at = NULL WHERE id = ?`, w.own)
		})
		testutil.RequireRefusal(t, asRuntime(t, runtime, w.link("confirming", w.own, w.ownHash)[0], fmt.Sprintf(`
			UPDATE withdrawals SET status = 'confirmed', chain_transaction_id = '%s', completed_at = clock_timestamp(),
			       updated_at = clock_timestamp() WHERE id = '%s'`, w.own, w.id)), "23514",
			"requires a confirmed chain transaction", "confirmed short of its depth")
	})
}
