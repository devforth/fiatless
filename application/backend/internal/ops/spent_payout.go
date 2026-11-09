package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The failure code the merchant sees, and the reason on every row the door moves.
	SpentPayoutCode    = "coins_spent_elsewhere"
	spentPayoutMessage = "Another transaction spent a coin this payout's transaction needed, so the payout was never " +
		"made; its amount and fee are available again."
	spentPayoutAuditAction = "withdrawal.failed_on_coins_spent_elsewhere"
)

// Why the door refused.
const (
	SpentCoinsNotProven    = "coins_not_proven_spent_elsewhere"
	SpentPayoutNotAwaiting = "payout_not_awaiting_its_coins"
)

type SpentPayoutRefusal struct {
	Code    string
	Message string
}

func (r *SpentPayoutRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidSpentPayout  = errors.New("invalid spent-coins payout request")
	ErrSpentPayoutNotFound = errors.New("no such withdrawal")
)

type FailSpentPayoutRequest struct {
	WithdrawalID uuid.UUID
	Reason       string
	// The person's word that the transaction that spent the coin is not this payout.
	SpenderIsNotThisPayout bool
	Operator               string
}

type FailedSpentPayout struct {
	WithdrawalID  uuid.UUID
	NetworkID     uuid.UUID
	FailureCode   string
	SpentBy       string
	ReleasedHolds int64
	ReleasedCoins int64
	AuditEventID  uuid.UUID
}

// Fails a Bitcoin payout one of whose coins a confirmed transaction that is none of its versions spent, so none can
// land, once a person attests that transaction is not this payout. Both holds and its coins still reserved go back;
// every open case closes, a reorg case too.
func FailSpentPayout(ctx context.Context, db *gorm.DB, request FailSpentPayoutRequest) (FailedSpentPayout, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" {
		return FailedSpentPayout{}, fmt.Errorf("%w: a withdrawal and an operator are required", ErrInvalidSpentPayout)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return FailedSpentPayout{}, fmt.Errorf("%w: %s", ErrInvalidSpentPayout, refusal)
	}
	if !request.SpenderIsNotThisPayout {
		return FailedSpentPayout{}, fmt.Errorf("%w: check on chain that the spending transaction did not pay this "+
			"payout's destination, then attest it with -spender-is-not-this-payout", ErrInvalidSpentPayout)
	}
	failed := FailedSpentPayout{WithdrawalID: request.WithdrawalID, FailureCode: SpentPayoutCode}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Cases first, then the payout: the order the lanes lock in.
		var cases []uuid.UUID
		if err := tx.Raw(`SELECT id FROM outbound_reconciliation_cases WHERE withdrawal_id = ? ORDER BY id FOR UPDATE`,
			request.WithdrawalID).Scan(&cases).Error; err != nil {
			return fmt.Errorf("lock the payout's reconciliation cases: %w", err)
		}
		var payout struct {
			BlockchainID uuid.UUID      `gorm:"column:blockchain_id"`
			Status       string         `gorm:"column:status"`
			Reservation  *uuid.UUID     `gorm:"column:reservation_id"`
			SpentBy      sql.NullString `gorm:"column:spent_by"`
			LeaseLapsed  bool           `gorm:"column:lease_lapsed"`
		}
		// Every version spends the one reservation.
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.status,
			       (SELECT version.reservation_id FROM bitcoin_transaction_intents AS version
			         WHERE version.withdrawal_id = withdrawal.id LIMIT 1) AS reservation_id,
			       public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id) AS spent_by,
			       COALESCE(withdrawal.lease_expires_at <= clock_timestamp(), FALSE) AS lease_lapsed
			  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrSpentPayoutNotFound
		}
		failed.NetworkID = payout.BlockchainID
		// Queued between sends, broadcast, or signing under a claim whose lease lapsed: no live claim sends its bytes.
		awaiting := payout.Status == "queued" || payout.Status == "broadcast" ||
			payout.Status == "signing" && payout.LeaseLapsed
		if payout.Reservation == nil || !awaiting {
			return &SpentPayoutRefusal{Code: SpentPayoutNotAwaiting, Message: fmt.Sprintf(
				"the payout is %s with no signed Bitcoin transaction waiting on its coins; retry once a claim in "+
					"flight lets it go, and fail one that never signed with fail-payout", payout.Status)}
		}
		if !payout.SpentBy.Valid {
			return &SpentPayoutRefusal{Code: SpentCoinsNotProven, Message: "no confirmed transaction other than this " +
				"payout's versions has spent one of its coins without paying its destination the amount; wait until " +
				"the UTXO ingester marks the coin spent"}
		}
		failed.SpentBy = payout.SpentBy.String
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: spentPayoutAuditAction,
			TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			Before: map[string]any{"status": payout.Status},
			After:  map[string]any{"status": "failed", "failure_code": SpentPayoutCode},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": failed.NetworkID.String(), "spent_by": failed.SpentBy,
				"reservation_id": payout.Reservation.String(), "spender_is_not_this_payout": true,
			},
		})
		if err != nil {
			return err
		}
		failed.AuditEventID = auditID
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if failed.ReleasedCoins, err = releaseSpentPayoutCoins(tx, *payout.Reservation, operator); err != nil {
			return err
		}
		closed := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?, failure_retryable = FALSE,
			       completed_at = ?, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
			 WHERE id = ? AND status = ?`, SpentPayoutCode, spentPayoutMessage, now, now, request.WithdrawalID,
			payout.Status)
		if closed.Error != nil {
			return fmt.Errorf("fail the payout: %w", closed.Error)
		}
		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = ?, released_by = ?, terminal_at = ?, updated_at = ?
			 WHERE withdrawal_id = ? AND status = 'active'`, SpentPayoutCode, operator, now, now, request.WithdrawalID)
		if released.Error != nil {
			return fmt.Errorf("release the payout's holds: %w", released.Error)
		}
		if closed.RowsAffected != 1 || released.RowsAffected != 2 {
			return fmt.Errorf("the payout changed while it was failed: %d withdrawal, %d holds",
				closed.RowsAffected, released.RowsAffected)
		}
		failed.ReleasedHolds = released.RowsAffected
		if err := tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'cancelled', next_attempt_at = NULL, resolution_code = ?, resolution_actor_id = ?,
			       resolution_audit_event_id = ?, resolved_at = ?, updated_at = ?
			 WHERE withdrawal_id = ? AND status IN ('pending','retry','operator_attention')`,
			SpentPayoutCode, operator, auditID, now, now, request.WithdrawalID).Error; err != nil {
			return fmt.Errorf("cancel the payout's cases: %w", err)
		}
		// Its coins are spent, so the reorged bytes can never land: their case ends and its freeze lifts.
		if _, err := outbound.SupersedeReorgCase(tx, request.WithdrawalID, outbound.Supersession{
			ActorType: models.AuditActorTypeAdminUser, Actor: operator, Code: SpentPayoutCode,
		}); err != nil {
			return err
		}
		if err := quarantine.End(tx, quarantine.Reconciliation, cases...); err != nil {
			return err
		}
		return quarantine.End(tx, quarantine.Payout, request.WithdrawalID)
	})
	if err != nil {
		return FailedSpentPayout{}, err
	}
	return failed, nil
}

// The coins still reserved go back to the treasury; a reservation whose coins were all spent is consumed already.
func releaseSpentPayoutCoins(tx *gorm.DB, reservationID uuid.UUID, operator string) (int64, error) {
	coins := tx.Exec(`
		UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL, updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ? AND status = 'reserved'`, reservationID)
	if coins.Error != nil {
		return 0, fmt.Errorf("return the payout's unspent coins: %w", coins.Error)
	}
	if err := tx.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'released', lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       release_reason_code = ?, released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'active'`, SpentPayoutCode, operator, reservationID).Error; err != nil {
		return 0, fmt.Errorf("release the payout's coin reservation: %w", err)
	}
	return coins.RowsAffected, nil
}
