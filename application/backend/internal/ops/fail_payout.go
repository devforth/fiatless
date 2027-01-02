package ops

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// What the merchant sees, and what the holds are released as: their guard checks that nothing can land.
	OperatorFailedCode    = "failed_by_operator"
	operatorFailedMessage = "An operator ended this payout because the treasury did not pay it; its amount and fee are available again."
	// What a sweep or a gas top-up keeps: no merchant reads it.
	operatorEndedMoveMessage = "An operator ended this transfer because it did not land; what it held is available again."

	failPayoutConsoleAction = "admin_console.withdrawals.fail"
	failPayoutAuditAction   = "withdrawal.failed_by_operator"
)

// Counted from the request, not the last requeue: a payout requeued by every claim would otherwise never be overdue.
const PayoutOverdueAfter = time.Hour

// Why the door refused.
const (
	FailPayoutInItsLane         = "payout_still_in_its_lane"
	FailPayoutAwaitsApproval    = "payout_awaits_approval"
	FailPayoutPaidAfterThePoint = "transfer_pays_this_payout"
	FailPayoutPaidByItsCoins    = "its_coins_paid_this_payout"
)

type FailPayoutRefusal = DoorRefusal

type FailPayoutRequest struct {
	WithdrawalID uuid.UUID
	// The person's word that they checked on chain that the treasury did not pay the payout.
	CheckedNotPaid bool
	// The transfers that look like this payout and that the person says paid something else.
	NotPaidBy []string
	ConsoleDoor
}

type FailedPayout struct {
	WithdrawalID uuid.UUID `json:"payout_id"`
	NetworkID    uuid.UUID `json:"network_id"`
	// failed; or, for a transaction of its own that landed, the status its lane ends it from in a minute.
	Status        string `json:"status"`
	ReleasedHolds int64  `json:"released_holds"`
	DoorAnswer
}

// Fails a payout the treasury did not pay, once nothing it signed can land, and gives back what it held. A confirmed one
// only where a reorg undid it; one whose own transaction landed short or unclear is ruled failed, and its lane ends it.
func FailPayout(ctx context.Context, db *gorm.DB, request FailPayoutRequest) (FailedPayout, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return FailedPayout{}, err
	}
	request.ConsoleDoor = door
	if db == nil || request.WithdrawalID == uuid.Nil {
		return FailedPayout{}, fmt.Errorf("%w: a payout is required", ErrInvalidConsoleDoor)
	}
	if !request.CheckedNotPaid {
		return FailedPayout{}, fmt.Errorf("%w: check on chain that the treasury did not pay the payout, and send "+
			"checked_not_paid", ErrInvalidConsoleDoor)
	}
	request.NotPaidBy = append([]string{}, request.NotPaidBy...) // never null in the audit rows
	var failed FailedPayout
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Before the payout's row: a recovery begun or accepted beside this one waits, or it waits.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize with the recovery: %w", err)
		}
		person, err := ConsoleDoorActor(tx, failPayoutConsoleAction, request.WithdrawalID.String(), door,
			map[string]any{"reason": door.Reason, "checked_not_paid": true, "not_paid_by": request.NotPaidBy},
			failPayoutAuditAction)
		if err != nil {
			return err
		}
		failed, err = failUnpaidPayout(tx, request, person)
		return err
	})
	if err != nil {
		return FailedPayout{}, err
	}
	return failed, nil
}

func failUnpaidPayout(tx *gorm.DB, request FailPayoutRequest, person string) (FailedPayout, error) {
	// The old database may have paid it: the accept lists its transfers and sends the payout to approval.
	var recovering bool
	if err := tx.Raw(`SELECT public.recovery_hold_open()`).Scan(&recovering).Error; err != nil {
		return FailedPayout{}, fmt.Errorf("read the recovery hold: %w", err)
	}
	if recovering {
		return FailedPayout{}, &DoorRefusal{Code: PayoutApprovalWhileRecover, Message: "A database restore is not finished: " +
			"the old database may have paid this payout. End it after an operator runs recovery-accept."}
	}
	payout, err := lockStuckPayout(tx, request.WithdrawalID)
	if err != nil {
		return FailedPayout{}, err
	}
	switch payout.Status {
	case "failed":
		return FailedPayout{}, &DoorRefusal{Code: PayoutEnded, Message: "This payout is already failed."}
	case "needs_approval":
		return FailedPayout{}, &DoorRefusal{Code: FailPayoutAwaitsApproval, Message: "This payout waits for approval. " +
			"To end it, use Reject."}
	}
	if err := payout.refuseInFlight(); err != nil {
		return FailedPayout{}, err
	}
	answer := FailedPayout{WithdrawalID: payout.ID, NetworkID: payout.BlockchainID, Status: "failed"}
	message := operatorEndedMoveMessage
	if payout.Kind == "payout" {
		message = operatorFailedMessage
		if err := refusePaid(tx, payout.ID, request.NotPaidBy); err != nil {
			return FailedPayout{}, err
		}
	}
	if payout.Unclear != nil {
		answer.Status = payout.Status
		answer.DoorAnswer, err = ruleSettlement(tx, request.ConsoleDoor, person, payout, "failed")
		return answer, err
	}
	if payout.Status == "confirmed" {
		answer.DoorAnswer, err = failReorgedPayout(tx, request.ConsoleDoor, person, payout, request.NotPaidBy)
		return answer, err
	}
	if !payout.Dead {
		return FailedPayout{}, refuseMayLand()
	}
	proof, err := payout.proofOfDeath(tx)
	if err != nil {
		return FailedPayout{}, err
	}
	if len(proof) == 0 && (payout.Status != "queued" || !payout.SetAside && !payout.Overdue) {
		return FailedPayout{}, &DoorRefusal{Code: FailPayoutInItsLane, Message: fmt.Sprintf("Fiatless may still pay this "+
			"payout by itself. Wait until it sets the payout aside, or until the payout waits in the queue and is %d "+
			"minutes old.", int(PayoutOverdueAfter.Minutes()))}
	}
	proof["blockchain_id"] = payout.BlockchainID.String()
	proof["not_paid_by"], proof["queued_since"] = request.NotPaidBy, payout.CreatedAt.UTC()
	if answer.DoorAnswer, err = recordDoorAudit(tx, request.ConsoleDoor, person, auditEntry{
		Action: failPayoutAuditAction, TargetType: "withdrawal", TargetID: payout.ID.String(),
		Before:   map[string]any{"status": payout.Status, "set_aside": payout.SetAside},
		After:    map[string]any{"status": "failed", "failure_code": OperatorFailedCode},
		Metadata: proof,
	}); err != nil {
		return FailedPayout{}, err
	}
	now, err := dbclock.Wall(tx)
	if err != nil {
		return FailedPayout{}, err
	}
	if err := payout.giveUpNonce(tx, now); err != nil {
		return FailedPayout{}, err
	}
	if err := payout.fail(tx, message, now); err != nil {
		return FailedPayout{}, err
	}
	answer.ReleasedHolds, err = payout.letGo(tx, OperatorFailedCode, person, answer.AuditEventID, now)
	return answer, err
}

// What proves that another transaction took the payout's nonce or its coins, for the audit row; empty for any other.
func (payout stuckPayout) proofOfDeath(tx *gorm.DB) (map[string]any, error) {
	switch {
	case payout.Nonce != nil:
		var proof struct {
			TxHash       string
			Position     int64
			Hash         string
			AccountNonce string
		}
		if err := tx.Raw(`
			SELECT intent.tx_hash, proof.block_position, proof.block_hash, proof.account_nonce::text
			  FROM evm_nonce_allocations AS allocation
			  JOIN signed_transaction_intents AS intent ON intent.evm_nonce_allocation_id = allocation.id
			  JOIN evm_nonce_consumption_proofs AS proof
			    ON proof.blockchain_id = allocation.blockchain_id AND proof.address = lower(allocation.address)
			   AND proof.nonce = allocation.nonce AND proof.retired_at IS NULL AND proof.followed_reorg_depth > 0
			   AND proof.block_position <= evm_nonce_proof_position(proof.blockchain_id, proof.followed_reorg_depth)
			  JOIN chain_blocks AS block
			    ON block.id = proof.block_id AND block.block_hash = proof.block_hash AND block.status = 'canonical'
			 WHERE allocation.id = ?
			 ORDER BY proof.block_position DESC LIMIT 1`, payout.Nonce.ID).
			Row().Scan(&proof.TxHash, &proof.Position, &proof.Hash, &proof.AccountNonce); err != nil {
			return nil, fmt.Errorf("read the proof that the payout's nonce was taken: %w", err)
		}
		return map[string]any{
			"tx_hash": proof.TxHash, "nonce": payout.Nonce.Nonce, "proof_block_position": proof.Position,
			"proof_block_hash": proof.Hash, "account_nonce": proof.AccountNonce,
		}, nil
	case payout.Reservation != nil:
		var spentBy, paidBy *string
		if err := tx.Raw(`SELECT public.bitcoin_payout_coin_spender(?, ?, FALSE), public.bitcoin_payout_coin_spender(?, ?, TRUE)`,
			payout.ID, payout.BlockchainID, payout.ID, payout.BlockchainID).Row().Scan(&spentBy, &paidBy); err != nil {
			return nil, fmt.Errorf("read what spent the payout's coins: %w", err)
		}
		// The holds' guard says the same; no list of the person's overrides it.
		if paidBy != nil {
			return nil, &DoorRefusal{Code: FailPayoutPaidByItsCoins, Message: "Transaction " + *paidBy + " spent this " +
				"payout's coins and paid it. Use \"This transaction paid it\" with that hash."}
		}
		// A reorg took the spend back between the two reads.
		if spentBy == nil {
			return nil, refuseMayLand()
		}
		return map[string]any{"spent_by": *spentBy, "reservation_id": payout.Reservation.String()}, nil
	default:
		return map[string]any{}, nil
	}
}

// Refuses while a transfer Fiatless knows paid exactly this payout, or an equal earlier one may still land, unless the
// person says of each that it paid something else.
func refusePaid(tx *gorm.DB, withdrawalID uuid.UUID, notPaidBy []string) error {
	var hashes []string
	// The payout page lists these same transfers (HELD_BY_SQL), so the person can tick each one named here.
	if err := tx.Raw(`
		SELECT tx_hash FROM public.payout_held_by(?)
		UNION
		SELECT tx_hash FROM public.payout_paid_at_its_nonce(?)
		 ORDER BY tx_hash`, withdrawalID, withdrawalID).
		Scan(&hashes).Error; err != nil {
		return fmt.Errorf("read the transfers that paid the payout: %w", err)
	}
	hashes = slices.DeleteFunc(hashes, func(hash string) bool { return slices.Contains(notPaidBy, hash) })
	if len(hashes) == 0 {
		return nil
	}
	return &DoorRefusal{Code: FailPayoutPaidAfterThePoint, Message: "A transfer of exactly this payout is on chain, or may " +
		"still land: " + strings.Join(hashes, ", ") + ". If it paid this payout, use \"This transaction paid it\", or " +
		"leave the payout as it is if it is confirmed. If it is for something else, tick that and try again."}
}

// The caller locked the payout, so only a trigger refuses this.
func (payout stuckPayout) fail(tx *gorm.DB, message string, now time.Time) error {
	if err := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = ?,
		       completed_at = ?, next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
		 WHERE id = ?`, OperatorFailedCode, message, now, now, payout.ID).Error; err != nil {
		return fmt.Errorf("fail the payout: %w", err)
	}
	return nil
}
