package ops

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// release-repeated-payout: a queued payout an incident's outflow pays exactly waits (sqlfrag.NoRepeatHold) until
// fail-payout fails it, or an operator states that outflow paid something else.

const RepeatedPayoutNotHeld = "payout_not_held_by_an_outflow"

type ReleaseRepeatedPayoutRequest struct {
	WithdrawalID uuid.UUID
	Operator     string
	Reason       string
}

type ReleasedRepeatedPayout struct {
	WithdrawalID uuid.UUID
	NetworkID    uuid.UUID
	// The outflows' transaction hashes it was released from.
	Transactions []string
	AuditEventID uuid.UUID
}

func ReleaseRepeatedPayout(
	ctx context.Context, db *gorm.DB, request ReleaseRepeatedPayoutRequest,
) (ReleasedRepeatedPayout, error) {
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return ReleasedRepeatedPayout{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return ReleasedRepeatedPayout{}, err
	}
	if db == nil || request.WithdrawalID == uuid.Nil {
		return ReleasedRepeatedPayout{}, fmt.Errorf("%w: -withdrawal is required", ErrInvalidFailPayout)
	}
	var released ReleasedRepeatedPayout
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var payout struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Status       string    `gorm:"column:status"`
			Held         bool      `gorm:"column:held"`
		}
		// Locked first, as fail-payout locks it: the two doors take turns, and a claim passes the row by.
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.chain_asset_id, withdrawal.status,
			       NOT `+sqlfrag.NoRepeatHold("withdrawal")+` AS held
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.id = ?
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrFailPayoutNotFound
		}
		if payout.Status != "queued" || !payout.Held {
			return &RecoveryRefusal{Code: RepeatedPayoutNotHeld, Message: fmt.Sprintf(
				"the payout is %s and no outflow holds it; this door releases only a queued payout that a treasury "+
					"incident's transaction pays exactly", payout.Status)}
		}
		var outflows []struct {
			TransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
			TxHash        string    `gorm:"column:tx_hash"`
		}
		if err := tx.Raw(`
			SELECT DISTINCT incident.chain_transaction_id, landed.tx_hash
			  FROM (SELECT incident.blockchain_id, incident.chain_asset_id, incident.chain_transaction_id`+
			sqlfrag.RepeatIncidents+`) AS incident
			  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
			 WHERE incident.blockchain_id = ? AND incident.chain_asset_id = ?
			   AND public.withdrawal_transfer_movement(?, incident.chain_transaction_id) = 'paid'
			   AND NOT EXISTS (SELECT 1 FROM repeated_payout_releases AS released
			                    WHERE released.withdrawal_id = ?
			                      AND released.chain_transaction_id = incident.chain_transaction_id)
			 ORDER BY landed.tx_hash`, payout.BlockchainID, payout.ChainAssetID, request.WithdrawalID,
			request.WithdrawalID).Scan(&outflows).Error; err != nil {
			return fmt.Errorf("find the outflows that pay the payout: %w", err)
		}
		if len(outflows) == 0 {
			return fmt.Errorf("the payout's hold names no outflow to release it from")
		}
		hashes := make([]string, 0, len(outflows))
		for _, outflow := range outflows {
			hashes = append(hashes, outflow.TxHash)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "withdrawal.repeated_payout_released", TargetType: "withdrawal",
			TargetID: request.WithdrawalID.String(),
			Before:   map[string]any{"status": payout.Status, "held_by": hashes},
			Metadata: map[string]any{"reason": request.Reason, "blockchain_id": payout.BlockchainID.String()},
		})
		if err != nil {
			return err
		}
		for _, outflow := range outflows {
			if err := tx.Exec(`
				INSERT INTO repeated_payout_releases (withdrawal_id, chain_transaction_id, audit_event_id)
				VALUES (?, ?, ?)`, request.WithdrawalID, outflow.TransactionID, auditID).Error; err != nil {
				return fmt.Errorf("release the payout from transaction %s: %w", outflow.TxHash, err)
			}
		}
		released = ReleasedRepeatedPayout{
			WithdrawalID: request.WithdrawalID, NetworkID: payout.BlockchainID, Transactions: hashes,
			AuditEventID: auditID,
		}
		return nil
	})
	if err != nil {
		return ReleasedRepeatedPayout{}, err
	}
	return released, nil
}

func runReleaseRepeatedPayout(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("release-repeated-payout", flag.ContinueOnError)
	set.SetOutput(output)
	withdrawal := set.String("withdrawal", "", "the queued withdrawal's id")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what the outflow paid, and how you checked")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	id, err := uuid.Parse(*withdrawal)
	if err != nil {
		return fmt.Errorf("-withdrawal must be a withdrawal uuid: %w", err)
	}
	released, err := ReleaseRepeatedPayout(ctx, db, ReleaseRepeatedPayoutRequest{
		WithdrawalID: id, Operator: *operator, Reason: *reason})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `released payout %s (chain %s)
  from:        %s
  audit event: %s

Its lane claims it on its next tick and sends it.
`, released.WithdrawalID, released.NetworkID, strings.Join(released.Transactions, ", "), released.AuditEventID)
	return nil
}
