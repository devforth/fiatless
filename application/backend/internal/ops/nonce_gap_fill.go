package ops

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why the door refused.
const (
	GapFillPayoutNotWaiting = "payout_not_waiting_on_its_nonce"
	GapFillNonceNotBelow    = "nonce_not_below_the_payout"
	GapFillNonceSignedByUs  = "nonce_signed_by_the_gateway"
	GapFillAlreadyRequested = "fill_already_requested"
	GapFillPaymentReorged   = "payment_at_nonce_reorged"
	GapFillNotTheTreasury   = "nonce_gap_not_at_the_treasury"

	nonceGapFillConsoleAction = "admin_console.withdrawals.fill_nonce_gap"
	nonceGapFillAction        = "withdrawal.nonce_gap_fill_requested"
)

type FillNonceGapRequest struct {
	// The EVM payout or gas top-up signed above the empty nonce.
	WithdrawalID uuid.UUID
	Nonce        string
	ConsoleDoor
}

type RequestedNonceFill struct {
	ID    uuid.UUID `json:"fill_id"`
	Nonce string    `json:"nonce"`
	DoorAnswer
}

// Asks the payout lane to fill an empty treasury nonce below a waiting payout with a zero-value transfer to the
// treasury itself. The lane signs it only while the nonce is the empty one at the scanner's latest canonical block; this
// door refuses a nonce the gateway signed at, unless its payout ended and left it empty, one a payment a reorg took may
// land at again (evm_payment_lost_at_nonce), or one not below the payout's.
func FillNonceGap(ctx context.Context, db *gorm.DB, request FillNonceGapRequest) (RequestedNonceFill, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return RequestedNonceFill{}, err
	}
	empty, err := strconv.ParseUint(strings.TrimSpace(request.Nonce), 10, 64)
	if err != nil || db == nil || request.WithdrawalID == uuid.Nil {
		return RequestedNonceFill{}, fmt.Errorf("%w: a payout and a whole nonce are required", ErrInvalidConsoleDoor)
	}
	nonce := strconv.FormatUint(empty, 10)
	requested := RequestedNonceFill{Nonce: nonce}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		person, err := ConsoleDoorActor(tx, nonceGapFillConsoleAction, request.WithdrawalID.String(), door,
			map[string]any{"nonce": nonce, "reason": door.Reason}, nonceGapFillAction)
		if err != nil {
			return err
		}
		var waiting []struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Address      string    `gorm:"column:address"`
			Nonce        string    `gorm:"column:nonce"`
			Below        bool      `gorm:"column:below"`
			Deposit      bool      `gorm:"column:deposit"`
		}
		if err := tx.Raw(`
			SELECT waiting.blockchain_id, waiting.address, waiting.nonce::text AS nonce,
			       ?::numeric < waiting.nonce AS below, withdrawal.source_address IS NOT NULL AS deposit
			  FROM withdrawals AS withdrawal
			  JOIN evm_waiting_nonces AS waiting ON waiting.withdrawal_id = withdrawal.id
			 WHERE withdrawal.id = ?
			   FOR UPDATE OF withdrawal`, nonce, request.WithdrawalID).Scan(&waiting).Error; err != nil {
			return fmt.Errorf("read the payout waiting above the nonce: %w", err)
		}
		if len(waiting) != 1 {
			return &DoorRefusal{Code: GapFillPayoutNotWaiting,
				Message: "the payout has no signed transaction waiting on its nonce"}
		}
		network, address := waiting[0].BlockchainID, waiting[0].Address
		// The lane signs a fill with the treasury key alone: a deposit address's gap is an operator's to fill by hand.
		if waiting[0].Deposit {
			return &DoorRefusal{Code: GapFillNotTheTreasury, Message: fmt.Sprintf(
				"the nonce gap is at deposit address %s, and the gateway fills only the treasury's: "+
					"send a transfer at nonce %s from that address yourself", address, nonce)}
		}
		if !waiting[0].Below {
			return &DoorRefusal{Code: GapFillNonceNotBelow, Message: fmt.Sprintf(
				"nonce %s is not below the payout's own nonce %s", nonce, waiting[0].Nonce)}
		}
		var signed, live bool
		var payment string
		if err := tx.Raw(`
			SELECT EXISTS (
			           SELECT 1 FROM evm_nonce_allocations AS ours
			             JOIN signed_transaction_intents AS intent ON intent.evm_nonce_allocation_id = ours.id
			            WHERE ours.blockchain_id = ? AND ours.address = ? AND ours.nonce = ?::numeric
			              AND NOT public.evm_nonce_left_empty(ours.id)),
			       EXISTS (SELECT 1 FROM evm_nonce_gap_fills
			                WHERE blockchain_id = ? AND address = ? AND nonce = ?::numeric AND status <> 'refused'),
			       COALESCE(public.evm_payment_lost_at_nonce(?, ?, ?::numeric), '')`,
			network, address, nonce, network, address, nonce, network, address, nonce).Row().
			Scan(&signed, &live, &payment); err != nil {
			return fmt.Errorf("read what the gateway signed at the nonce: %w", err)
		}
		if signed {
			return &DoorRefusal{Code: GapFillNonceSignedByUs, Message: fmt.Sprintf(
				"the gateway signed a transaction at nonce %s; filling it would take that transaction's nonce", nonce)}
		}
		if payment != "" {
			return &DoorRefusal{Code: GapFillPaymentReorged, Message: fmt.Sprintf(
				"a payout was confirmed on transaction %s at nonce %s, and a reorg took it: a fill would cancel it for good. "+
					"If a lower nonce is empty, fill that one first. The runbook's PayoutOffChain says what comes next",
				payment, nonce)}
		}
		if live {
			return &DoorRefusal{Code: GapFillAlreadyRequested,
				Message: fmt.Sprintf("a fill of nonce %s is already requested", nonce)}
		}
		requested.DoorAnswer, err = recordDoorAudit(tx, door, person, auditEntry{
			Action: nonceGapFillAction, TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			After: map[string]any{"nonce": nonce},
			Metadata: map[string]any{
				"blockchain_id": network.String(), "treasury": address, "payout_nonce": waiting[0].Nonce,
			},
		})
		if err != nil {
			return err
		}
		if err := tx.Raw(`
			INSERT INTO evm_nonce_gap_fills (
				blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
			VALUES (?, ?, ?::numeric, ?, ?, ?, ?)
			RETURNING id`, network, address, nonce, request.WithdrawalID, person, door.Reason,
			requested.AuditEventID).Row().Scan(&requested.ID); err != nil {
			return fmt.Errorf("record the nonce gap fill: %w", err)
		}
		return nil
	})
	if err != nil {
		return RequestedNonceFill{}, err
	}
	return requested, nil
}
