package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The failure code the merchant sees, and the reason on every row the door moves.
	ConsumedPayoutCode    = "nonce_consumed_elsewhere"
	consumedPayoutMessage = "Another transaction took this payout's nonce, so the payout was never made; " +
		"its amount and fee are available again."
	consumedPayoutConsoleAction = "admin_console.withdrawals.fail_consumed_nonce"
	consumedPayoutAuditAction   = "withdrawal.failed_on_consumed_nonce"
)

// Why the door refused.
const (
	ConsumedNonceNotProven = "nonce_not_proven_consumed"
	ConsumedPayoutNotStuck = "payout_not_awaiting_its_nonce"
	ConsumedPayoutInFlight = "reconciliation_in_flight"
)

type ConsumedPayoutRefusal struct {
	Code    string
	Message string
}

func (r *ConsumedPayoutRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidConsumedPayout  = errors.New("invalid consumed-nonce payout request")
	ErrConsumedPayoutNotFound = errors.New("no such withdrawal")
)

type FailConsumedPayoutRequest struct {
	WithdrawalID uuid.UUID
	Reason       string
	// The person's word that the transaction that took the nonce is not this payout.
	ConsumerIsNotThisPayout bool
	// The audit row the console wrote before calling; it names the person.
	ConsoleAuditEventID uuid.UUID
	// The API key that called.
	Operator string
}

// The CLI prints every field; the door sends what is not the payout's own (getPayout reads its status).
type FailedConsumedPayout struct {
	WithdrawalID        uuid.UUID `json:"payout_id"`
	NetworkID           uuid.UUID `json:"network_id"`
	Status              string    `json:"-"`
	FailureCode         string    `json:"-"`
	TxHash              string    `json:"tx_hash"`
	Nonce               string    `json:"nonce"`
	ProofBlockPosition  int64     `json:"proof_block_position"`
	ProofBlockHash      string    `json:"proof_block_hash"`
	AccountNonce        string    `json:"account_nonce"`
	ReleasedHolds       int64     `json:"released_holds"`
	AuditEventID        uuid.UUID `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
	FailedBy            string    `json:"by"`
	FailedAt            time.Time `json:"at"`
}

type consumedPayoutAllocation struct {
	AllocationID uuid.UUID `gorm:"column:allocation_id"`
	Status       string    `gorm:"column:status"`
	Address      string    `gorm:"column:address"`
	Nonce        string    `gorm:"column:nonce"`
	IntentID     uuid.UUID `gorm:"column:intent_id"`
	TxHash       string    `gorm:"column:tx_hash"`
}

// Fails an EVM payout whose nonce another transaction took, once a person attests the consumer is not this payout
// and a proof holds at a confirmed block no followed reorg can revert. Both holds go back to the ledger; every open
// case closes, a reorg case too.
func FailConsumedPayout(
	ctx context.Context, db *gorm.DB, request FailConsumedPayoutRequest,
) (FailedConsumedPayout, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || request.WithdrawalID == uuid.Nil || request.ConsoleAuditEventID == uuid.Nil || operator == "" {
		return FailedConsumedPayout{}, fmt.Errorf("%w: withdrawal, console audit event and operator are required",
			ErrInvalidConsumedPayout)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return FailedConsumedPayout{}, fmt.Errorf("%w: %s", ErrInvalidConsumedPayout, refusal)
	}
	if !request.ConsumerIsNotThisPayout {
		return FailedConsumedPayout{}, fmt.Errorf("%w: a person must attest the consumer is not this payout",
			ErrInvalidConsumedPayout)
	}

	var failed FailedConsumedPayout
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		person, err := consumedPayoutConsoleActor(tx, request.WithdrawalID, request.ConsoleAuditEventID, reason)
		if err != nil {
			return err
		}
		// Cases first, then the payout: the order the reconciliation lane locks in.
		var cases []struct {
			ID     uuid.UUID `gorm:"column:id"`
			Status string    `gorm:"column:status"`
		}
		if err := tx.Raw(`
			SELECT id, status FROM outbound_reconciliation_cases WHERE withdrawal_id = ? ORDER BY id FOR UPDATE`,
			request.WithdrawalID).Scan(&cases).Error; err != nil {
			return fmt.Errorf("lock the payout's reconciliation cases: %w", err)
		}
		var withdrawal struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			Kind         string    `gorm:"column:kind"`
		}
		found := tx.Raw(`SELECT blockchain_id, status, kind FROM withdrawals WHERE id = ? FOR UPDATE`,
			request.WithdrawalID).Scan(&withdrawal)
		if found.Error != nil {
			return fmt.Errorf("lock the withdrawal: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrConsumedPayoutNotFound
		}
		var signed []consumedPayoutAllocation
		if err := tx.Raw(`
			SELECT allocation.id AS allocation_id, allocation.status, allocation.address,
			       allocation.nonce::text AS nonce, intent.id AS intent_id, intent.tx_hash
			  FROM evm_nonce_allocations AS allocation
			  JOIN signed_transaction_intents AS intent
			    ON intent.evm_nonce_allocation_id = allocation.id
			   AND intent.withdrawal_id = allocation.withdrawal_id
			   AND intent.protocol = 'evm'
			 WHERE allocation.withdrawal_id = ?
			   AND allocation.status IN ('broadcast','reconciliation_required')
			   FOR UPDATE OF allocation`, request.WithdrawalID).Scan(&signed).Error; err != nil {
			return fmt.Errorf("lock the payout's nonce allocation: %w", err)
		}
		var reorged bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM outbound_canonical_reorg_cases
			WHERE withdrawal_id = ? AND status <> 'resolved')`, request.WithdrawalID).Row().Scan(&reorged); err != nil {
			return fmt.Errorf("read the payout's reorg case: %w", err)
		}
		if len(signed) != 1 ||
			(withdrawal.Status != "broadcast" || signed[0].Status != "broadcast") &&
				(withdrawal.Status != "signing" || signed[0].Status != "reconciliation_required") &&
				// A reorg took the block settlement linked it to.
				(withdrawal.Status != "confirming" || signed[0].Status != "broadcast" || !reorged) {
			return &ConsumedPayoutRefusal{Code: ConsumedPayoutNotStuck, Message: fmt.Sprintf(
				"the payout is %s with no signed transaction waiting on its nonce", withdrawal.Status)}
		}
		allocation := signed[0]
		for _, open := range cases {
			if open.Status == "running" {
				return &ConsumedPayoutRefusal{Code: ConsumedPayoutInFlight,
					Message: "a reconciliation of this payout is running; try again once it finishes"}
			}
		}
		var proof struct {
			Position     int64  `gorm:"column:block_position"`
			Hash         string `gorm:"column:block_hash"`
			AccountNonce string `gorm:"column:account_nonce"`
		}
		proven := tx.Raw(`
			SELECT proof.block_position, proof.block_hash, proof.account_nonce::text AS account_nonce
			  FROM evm_nonce_consumption_proofs AS proof
			  JOIN chain_blocks AS block
			    ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
			   AND block.position = proof.block_position AND block.block_hash = proof.block_hash
			   AND block.status = 'canonical'
			 WHERE proof.blockchain_id = ? AND proof.address = lower(?) AND proof.nonce = ?::numeric
			   AND proof.followed_reorg_depth > 0
			   AND proof.block_position <= evm_nonce_proof_position(proof.blockchain_id, proof.followed_reorg_depth)
			   AND NOT EXISTS (SELECT 1 FROM evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
			   AND evm_payout_nonce_consumed_elsewhere(proof.blockchain_id, proof.address, proof.nonce, ?)
			 ORDER BY proof.block_position DESC
			 LIMIT 1`, withdrawal.BlockchainID, allocation.Address, allocation.Nonce, allocation.TxHash).
			Scan(&proof)
		if proven.Error != nil {
			return fmt.Errorf("read the nonce consumption proof: %w", proven.Error)
		}
		if proven.RowsAffected != 1 {
			return &ConsumedPayoutRefusal{Code: ConsumedNonceNotProven, Message: "nothing proves, at a block the " +
				"chain has confirmed below the deepest reorg its scanner follows, that another transaction took " +
				"this payout's nonce while its own transaction is not on chain"}
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   person,
			Action:     consumedPayoutAuditAction,
			TargetType: "withdrawal",
			TargetID:   request.WithdrawalID.String(),
			Before:     map[string]any{"status": withdrawal.Status, "nonce_allocation_status": allocation.Status},
			After:      map[string]any{"status": "failed", "failure_code": ConsumedPayoutCode},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": withdrawal.BlockchainID.String(),
				"tx_hash": allocation.TxHash, "nonce": allocation.Nonce,
				"proof_block_position": proof.Position, "proof_block_hash": proof.Hash,
				"account_nonce": proof.AccountNonce, "consumer_is_not_this_payout": true,
				"console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
			},
		})
		if err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		// A sweep holds its fee alone; every other kind its principal too.
		holds := int64(2)
		if withdrawal.Kind == string(models.WithdrawalKindSweep) {
			holds = 1
		}
		released, err := failConsumedPayoutRows(tx, request.WithdrawalID, withdrawal.Status, holds, allocation,
			person, auditID, now)
		if err != nil {
			return err
		}
		caseIDs := make([]uuid.UUID, 0, len(cases))
		for _, open := range cases {
			caseIDs = append(caseIDs, open.ID)
		}
		if err := quarantine.End(tx, quarantine.Reconciliation, caseIDs...); err != nil {
			return err
		}
		if err := quarantine.End(tx, quarantine.Payout, request.WithdrawalID); err != nil {
			return err
		}
		failed = FailedConsumedPayout{
			WithdrawalID: request.WithdrawalID, NetworkID: withdrawal.BlockchainID, Status: "failed",
			FailureCode: ConsumedPayoutCode, TxHash: allocation.TxHash, Nonce: allocation.Nonce,
			ProofBlockPosition: proof.Position, ProofBlockHash: proof.Hash, AccountNonce: proof.AccountNonce,
			ReleasedHolds: released, AuditEventID: auditID, ConsoleAuditEventID: request.ConsoleAuditEventID,
			FailedBy: person, FailedAt: now,
		}
		return nil
	})
	if err != nil {
		return FailedConsumedPayout{}, err
	}
	return failed, nil
}

// Write order matters: the allocation's guard checks the proof, and the holds' guard checks the allocation.
func failConsumedPayoutRows(
	tx *gorm.DB, withdrawalID uuid.UUID, withdrawalStatus string, holds int64, allocation consumedPayoutAllocation,
	person string, auditID uuid.UUID, now time.Time,
) (int64, error) {
	replaced := tx.Exec(`
		UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = ?
		 WHERE id = ? AND status = ?`, now, allocation.AllocationID, allocation.Status)
	if replaced.Error != nil {
		return 0, fmt.Errorf("mark the payout's nonce taken: %w", replaced.Error)
	}
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = ?,
		       completed_at = ?, next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
		 WHERE id = ? AND status = ?`, ConsumedPayoutCode, consumedPayoutMessage, now, now, withdrawalID,
		withdrawalStatus)
	if failed.Error != nil {
		return 0, fmt.Errorf("fail the payout: %w", failed.Error)
	}
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?, terminal_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status = 'active'`, ConsumedPayoutCode, person, now, now, withdrawalID)
	if released.Error != nil {
		return 0, fmt.Errorf("release the payout's holds: %w", released.Error)
	}
	if replaced.RowsAffected != 1 || failed.RowsAffected != 1 || released.RowsAffected != holds {
		return 0, fmt.Errorf("the payout changed while it was failed: %d allocation, %d withdrawal, %d holds",
			replaced.RowsAffected, failed.RowsAffected, released.RowsAffected)
	}
	if err := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'cancelled', next_attempt_at = NULL, resolution_code = ?, resolution_actor_id = ?,
		       resolution_audit_event_id = ?, resolved_at = ?, updated_at = ?
		 WHERE signed_transaction_intent_id = ? AND status IN ('pending','retry','operator_attention')`,
		ConsumedPayoutCode, person, auditID, now, now, allocation.IntentID).Error; err != nil {
		return 0, fmt.Errorf("cancel the payout's cases: %w", err)
	}
	// The nonce is taken, so the reorged bytes can never land: their case ends and its freeze lifts.
	if _, err := outbound.SupersedeReorgCase(tx, withdrawalID, outbound.Supersession{
		ActorType: models.AuditActorTypeAdminUser, Actor: person, Code: ConsumedPayoutCode,
	}); err != nil {
		return 0, err
	}
	return released.RowsAffected, nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very decision.
func consumedPayoutConsoleActor(tx *gorm.DB, withdrawalID, eventID uuid.UUID, reason string) (string, error) {
	var audit struct {
		ActorType, ActorID, Action, TargetID string
		Reason, Attested                     sql.NullString
		Fresh                                bool
	}
	err := tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id,
		       audit.after_state ->> 'reason', audit.after_state ->> 'consumer_is_not_this_payout',
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp()
		  FROM audit_events AS audit WHERE audit.id = ?`, eventID).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Reason,
		&audit.Attested, &audit.Fresh)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidConsumedPayout, eventID)
	}
	if err != nil {
		return "", fmt.Errorf("read the console audit event: %w", err)
	}
	if audit.ActorType != "admin_user" || audit.Action != consumedPayoutConsoleAction {
		return "", fmt.Errorf("%w: audit event %s is not a console operator's decision on a consumed nonce",
			ErrInvalidConsumedPayout, eventID)
	}
	// Once the payout fails it is terminal, so an event naming it can succeed only once.
	if !strings.EqualFold(audit.TargetID, withdrawalID.String()) || audit.Reason.String != reason ||
		audit.Attested.String != "true" {
		return "", fmt.Errorf("%w: console audit event %s records another decision", ErrInvalidConsumedPayout, eventID)
	}
	if !audit.Fresh {
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes",
			ErrInvalidConsumedPayout, eventID)
	}
	return audit.ActorID, nil
}
