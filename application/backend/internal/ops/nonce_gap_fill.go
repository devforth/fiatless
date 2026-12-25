package ops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const nonceGapFillAction = "withdrawal.nonce_gap_fill_requested"

// Why the door refused.
const (
	GapFillPayoutNotWaiting = "payout_not_waiting_on_its_nonce"
	GapFillNonceNotBelow    = "nonce_not_below_the_payout"
	GapFillNonceSignedByUs  = "nonce_signed_by_the_gateway"
	GapFillAlreadyRequested = "fill_already_requested"
	GapFillNotTheTreasury   = "nonce_gap_not_at_the_treasury"
)

var ErrInvalidNonceGapFill = errors.New("invalid nonce gap fill request")

type NonceGapFillRefusal struct {
	Code    string
	Message string
}

func (r *NonceGapFillRefusal) Error() string { return r.Code + ": " + r.Message }

type NonceGapFillRequest struct {
	// The EVM payout signed above the empty nonce.
	WithdrawalID uuid.UUID
	Nonce        uint64
	Operator     string
	Reason       string
}

type RequestedNonceGapFill struct {
	ID           uuid.UUID
	WithdrawalID uuid.UUID
	BlockchainID uuid.UUID
	Treasury     string
	Nonce        string
	PayoutNonce  string
	AuditEventID uuid.UUID
}

// Asks the payout lane to fill an empty treasury nonce below a waiting payout with a zero-value transfer to the
// treasury itself. The lane signs it only while the nonce is the empty one at the scanner's latest canonical block;
// this door refuses a nonce the gateway signed at, but for a failed payout's a reorg took, or one not below the payout's.
func RequestNonceGapFill(ctx context.Context, db *gorm.DB, request NonceGapFillRequest) (RequestedNonceGapFill, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" {
		return RequestedNonceGapFill{}, fmt.Errorf("%w: a withdrawal and an operator are required", ErrInvalidNonceGapFill)
	}
	if refusal := auditTextRefusal(operator, reason, 500); refusal != "" {
		return RequestedNonceGapFill{}, fmt.Errorf("%w: %s", ErrInvalidNonceGapFill, refusal)
	}
	nonce := strconv.FormatUint(request.Nonce, 10)
	requested := RequestedNonceGapFill{WithdrawalID: request.WithdrawalID, Nonce: nonce}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var waiting []struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Address      string    `gorm:"column:address"`
			Nonce        string    `gorm:"column:nonce"`
			Below        bool      `gorm:"column:below"`
			Deposit      bool      `gorm:"column:deposit"`
		}
		if err := tx.Raw(`
			SELECT withdrawal.blockchain_id, allocation.address, allocation.nonce::text AS nonce,
			       ?::numeric < allocation.nonce AS below, withdrawal.source_address IS NOT NULL AS deposit
			  FROM withdrawals AS withdrawal
			  JOIN evm_nonce_allocations AS allocation
			    ON allocation.withdrawal_id = withdrawal.id AND allocation.blockchain_id = withdrawal.blockchain_id
			  JOIN signed_transaction_intents AS intent
			    ON intent.evm_nonce_allocation_id = allocation.id AND intent.withdrawal_id = withdrawal.id
			 WHERE withdrawal.id = ?
			   -- Not on chain yet, or taken by a reorg with the one below it, and sent again.
			   AND (allocation.status IN ('broadcast', 'reconciliation_required') OR allocation.status = 'confirmed'
			        AND (withdrawal.status = 'confirmed' OR withdrawal.kind <> 'payout') AND EXISTS (
			            SELECT 1 FROM chain_transactions AS reverted
			             WHERE reverted.id = withdrawal.chain_transaction_id AND reverted.tx_hash = intent.tx_hash
			               AND reverted.state = 'reverted'))
			   FOR UPDATE OF withdrawal`, nonce, request.WithdrawalID).Scan(&waiting).Error; err != nil {
			return fmt.Errorf("read the payout waiting above the nonce: %w", err)
		}
		if len(waiting) != 1 {
			return &NonceGapFillRefusal{Code: GapFillPayoutNotWaiting,
				Message: "the payout has no signed transaction waiting on its nonce"}
		}
		// The lane signs a fill with the treasury key alone: a deposit address's gap is an operator's to fill by hand.
		if waiting[0].Deposit {
			return &NonceGapFillRefusal{Code: GapFillNotTheTreasury, Message: fmt.Sprintf(
				"the nonce gap is at deposit address %s, and the gateway fills only the treasury's: "+
					"send a transfer at nonce %s from that address yourself", waiting[0].Address, nonce)}
		}
		if !waiting[0].Below {
			return &NonceGapFillRefusal{Code: GapFillNonceNotBelow, Message: fmt.Sprintf(
				"nonce %s is not below the payout's own nonce %s", nonce, waiting[0].Nonce)}
		}
		requested.BlockchainID, requested.Treasury, requested.PayoutNonce =
			waiting[0].BlockchainID, waiting[0].Address, waiting[0].Nonce
		var signed, live bool
		if err := tx.Raw(`
			SELECT EXISTS (
			           SELECT 1 FROM evm_nonce_allocations AS ours
			             JOIN signed_transaction_intents AS intent ON intent.evm_nonce_allocation_id = ours.id
			            WHERE ours.blockchain_id = ? AND ours.address = ? AND ours.nonce = ?::numeric
			              -- A failed payout a reorg took is never sent again, so its nonce is free to fill.
			              AND NOT EXISTS (
			                  SELECT 1 FROM withdrawals AS payout
			                    JOIN chain_transactions AS reverted ON reverted.id = payout.chain_transaction_id
			                   WHERE payout.id = ours.withdrawal_id AND payout.kind = 'payout' AND payout.status = 'failed'
			                     AND reverted.tx_hash = intent.tx_hash AND reverted.state = 'reverted')),
			       EXISTS (SELECT 1 FROM evm_nonce_gap_fills
			                WHERE blockchain_id = ? AND address = ? AND nonce = ?::numeric AND status <> 'refused')`,
			requested.BlockchainID, requested.Treasury, nonce,
			requested.BlockchainID, requested.Treasury, nonce).Row().Scan(&signed, &live); err != nil {
			return fmt.Errorf("read what the gateway signed at the nonce: %w", err)
		}
		if signed {
			return &NonceGapFillRefusal{Code: GapFillNonceSignedByUs, Message: fmt.Sprintf(
				"the gateway signed a transaction at nonce %s; filling it would take that transaction's nonce", nonce)}
		}
		if live {
			return &NonceGapFillRefusal{Code: GapFillAlreadyRequested,
				Message: fmt.Sprintf("a fill of nonce %s is already requested", nonce)}
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: nonceGapFillAction,
			TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			After: map[string]any{"nonce": nonce},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": requested.BlockchainID.String(),
				"treasury": requested.Treasury, "payout_nonce": requested.PayoutNonce,
			},
		})
		if err != nil {
			return err
		}
		requested.AuditEventID = auditID
		var inserted struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		if err := tx.Raw(`
			INSERT INTO evm_nonce_gap_fills (
				blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
			VALUES (?, ?, ?::numeric, ?, ?, ?, ?)
			RETURNING id`, requested.BlockchainID, requested.Treasury, nonce, request.WithdrawalID, operator, reason,
			auditID).Scan(&inserted).Error; err != nil {
			return fmt.Errorf("record the nonce gap fill: %w", err)
		}
		requested.ID = inserted.ID
		return nil
	})
	if err != nil {
		return RequestedNonceGapFill{}, err
	}
	return requested, nil
}
