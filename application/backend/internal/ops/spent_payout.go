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
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The failure code the merchant sees, and the reason on every row the door moves.
	SpentPayoutCode    = "coins_spent_elsewhere"
	spentPayoutMessage = "Another transaction spent a coin this payout's transaction needed, so the payout was never " +
		"made; its amount and fee are available again."
	spentPayoutAuditAction = "withdrawal.failed_on_coins_spent_elsewhere"

	// The reason on every row settle-spent-payout moves.
	PaidPayoutCode        = "paid_by_another_transaction"
	paidPayoutAuditAction = "withdrawal.confirmed_on_the_transaction_that_paid_it"
)

// Why the door refused.
const (
	SpentCoinsNotProven    = "coins_not_proven_spent_elsewhere"
	SpentPayoutNotAwaiting = "payout_not_awaiting_its_coins"
	// Both doors: the payout is on a network of another family.
	SpentPayoutNotBitcoin = "payout_not_bitcoin"
	// fail-spent-payout: a transaction that spent its coins paid it, so it is settled, never failed.
	SpentPayoutPaid = "spender_paid_this_payout"
	// settle-spent-payout: no such transaction.
	SpenderNotProvenPaid = "spender_not_proven_paid"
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

type spentPayout struct {
	BlockchainID uuid.UUID      `gorm:"column:blockchain_id"`
	Status       string         `gorm:"column:status"`
	Reservation  *uuid.UUID     `gorm:"column:reservation_id"`
	SpentBy      sql.NullString `gorm:"column:spent_by"`
	PaidBy       sql.NullString `gorm:"column:paid_by"`
	LeaseLapsed  bool           `gorm:"column:lease_lapsed"`
	Bitcoin      bool           `gorm:"column:bitcoin"`
	Network      string         `gorm:"column:network"`
	cases        []uuid.UUID
}

// Cases first, then the payout: the order the lanes lock in. Queued between sends, broadcast, or signing under a
// claim whose lease lapsed: no live claim sends its bytes.
func lockSpentPayout(tx *gorm.DB, withdrawalID uuid.UUID) (spentPayout, error) {
	var payout spentPayout
	if err := tx.Raw(`SELECT id FROM outbound_reconciliation_cases WHERE withdrawal_id = ? ORDER BY id FOR UPDATE`,
		withdrawalID).Scan(&payout.cases).Error; err != nil {
		return spentPayout{}, fmt.Errorf("lock the payout's reconciliation cases: %w", err)
	}
	// Every version spends the one reservation.
	found := tx.Raw(`
		SELECT withdrawal.blockchain_id, withdrawal.status,
		       (SELECT version.reservation_id FROM bitcoin_transaction_intents AS version
		         WHERE version.withdrawal_id = withdrawal.id LIMIT 1) AS reservation_id,
		       public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id) AS spent_by,
		       public.bitcoin_payout_paid_by(withdrawal.id, withdrawal.blockchain_id) AS paid_by,
		       COALESCE(withdrawal.lease_expires_at <= clock_timestamp(), FALSE) AS lease_lapsed,
		       EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
		                WHERE runtime.blockchain_id = withdrawal.blockchain_id AND runtime.namespace = 'bip122') AS bitcoin,
		       (SELECT blockchain.name || ' ' || blockchain.network FROM blockchains AS blockchain
		         WHERE blockchain.id = withdrawal.blockchain_id) AS network
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
		   FOR UPDATE OF withdrawal`, withdrawalID).Scan(&payout)
	if found.Error != nil {
		return spentPayout{}, fmt.Errorf("lock the payout: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return spentPayout{}, ErrSpentPayoutNotFound
	}
	if !payout.Bitcoin {
		return spentPayout{}, &SpentPayoutRefusal{Code: SpentPayoutNotBitcoin, Message: fmt.Sprintf(
			"settle-spent-payout and fail-spent-payout end Bitcoin payouts, and this one is on %s: follow its own "+
				"family's part of https://devforth.github.io/fiatless/operate/alerts/payouts#outboundreconciliationneedsanoperator", payout.Network)}
	}
	awaiting := payout.Status == "queued" || payout.Status == "broadcast" ||
		payout.Status == "signing" && payout.LeaseLapsed
	if payout.Reservation == nil || !awaiting {
		return spentPayout{}, &SpentPayoutRefusal{Code: SpentPayoutNotAwaiting, Message: fmt.Sprintf(
			"the payout is %s with no signed Bitcoin transaction waiting on its coins; retry once a claim in "+
				"flight lets it go, and fail one that never signed with Fail payout on its console page", payout.Status)}
	}
	return payout, nil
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
		payout, err := lockSpentPayout(tx, request.WithdrawalID)
		if err != nil {
			return err
		}
		failed.NetworkID = payout.BlockchainID
		if payout.PaidBy.Valid {
			return &SpentPayoutRefusal{Code: SpentPayoutPaid, Message: fmt.Sprintf("confirmed transaction %s, none "+
				"of this payout's versions, spent one of its coins and paid its destination the amount: if it is this "+
				"payout, confirm the payout on it with settle-spent-payout", payout.PaidBy.String)}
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
		if failed.ReleasedCoins, err = releaseSpentPayoutCoins(tx, *payout.Reservation, operator, SpentPayoutCode); err != nil {
			return err
		}
		closed := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       completed_at = ?, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
			 WHERE id = ? AND status = ?`, SpentPayoutCode, spentPayoutMessage, now, now, request.WithdrawalID,
			payout.Status)
		if closed.Error != nil {
			return fmt.Errorf("fail the payout: %w", closed.Error)
		}
		if closed.RowsAffected != 1 {
			return fmt.Errorf("the payout changed while it was failed: %d withdrawal", closed.RowsAffected)
		}
		if failed.ReleasedHolds, err = releaseSpentPayoutHolds(tx, request.WithdrawalID, SpentPayoutCode, operator, now); err != nil {
			return err
		}
		return endSpentPayoutCases(tx, request.WithdrawalID, payout.cases, SpentPayoutCode, operator, auditID, now)
	})
	if err != nil {
		return FailedSpentPayout{}, err
	}
	return failed, nil
}

type SettleSpentPayoutRequest struct {
	WithdrawalID uuid.UUID
	Reason       string
	// The person's word that the transaction that spent the coin and paid the destination is this payout.
	SpenderIsThisPayout bool
	Operator            string
}

type SettledSpentPayout struct {
	WithdrawalID uuid.UUID
	NetworkID    uuid.UUID
	PaidBy       string
	// The paying transaction's treasury movements this door posted; zero when the ledger already counted them.
	PostedEffects int64
	ReleasedHolds int64
	ReleasedCoins int64
	AuditEventID  uuid.UUID
}

// Confirms a Bitcoin payout on the confirmed transaction, none of its versions, that spent one of its coins and paid its
// destination the amount (a version altered in flight, or the payout made by hand), once a person attests it is this
// payout. The ledger counts that transaction's treasury movement once: as the branch or a Count already did, or posted
// here, and its link to the payout keeps the branch off it after. So both holds go back instead of posting again.
func SettleSpentPayout(ctx context.Context, db *gorm.DB, request SettleSpentPayoutRequest) (SettledSpentPayout, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" {
		return SettledSpentPayout{}, fmt.Errorf("%w: a withdrawal and an operator are required", ErrInvalidSpentPayout)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return SettledSpentPayout{}, fmt.Errorf("%w: %s", ErrInvalidSpentPayout, refusal)
	}
	if !request.SpenderIsThisPayout {
		return SettledSpentPayout{}, fmt.Errorf("%w: check on chain that the spending transaction paid this payout's "+
			"destination its amount and is this payout, then attest it with -spender-is-this-payout",
			ErrInvalidSpentPayout)
	}
	settled := SettledSpentPayout{WithdrawalID: request.WithdrawalID}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		payout, err := lockSpentPayout(tx, request.WithdrawalID)
		if err != nil {
			return err
		}
		settled.NetworkID = payout.BlockchainID
		if !payout.PaidBy.Valid {
			return &SpentPayoutRefusal{Code: SpenderNotProvenPaid, Message: "no confirmed transaction other than this " +
				"payout's versions has spent one of its coins and paid its destination the amount; wait until the UTXO " +
				"ingester marks the coin spent, and fail one whose spender did not pay it with fail-spent-payout"}
		}
		settled.PaidBy = payout.PaidBy.String
		// Shared, as the branch takes it: a Count waits, so the pin read below stays the newest.
		if err := treasurycustody.LockShared(tx, payout.BlockchainID); err != nil {
			return err
		}
		var spender uuid.UUID
		if err := tx.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ? AND state = 'confirmed'`,
			payout.BlockchainID, settled.PaidBy).Row().Scan(&spender); err != nil {
			return fmt.Errorf("load the transaction that paid the payout: %w", err)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: paidPayoutAuditAction,
			TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			Before: map[string]any{"status": payout.Status},
			After:  map[string]any{"status": "confirmed", "tx_hash": settled.PaidBy},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": settled.NetworkID.String(), "paid_by": settled.PaidBy,
				"reservation_id": payout.Reservation.String(), "spender_is_this_payout": true,
			},
		})
		if err != nil {
			return err
		}
		settled.AuditEventID = auditID
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := confirmOnSpender(tx, request.WithdrawalID, payout, spender, settled.PaidBy, now); err != nil {
			return err
		}
		if settled.PostedEffects, err = postSpenderTreasuryMovement(tx, spender, operator); err != nil {
			return err
		}
		if settled.ReleasedHolds, err = releaseSpentPayoutHolds(tx, request.WithdrawalID, PaidPayoutCode, operator, now); err != nil {
			return err
		}
		if settled.ReleasedCoins, err = releaseSpentPayoutCoins(tx, *payout.Reservation, operator, PaidPayoutCode); err != nil {
			return err
		}
		return endSpentPayoutCases(tx, request.WithdrawalID, payout.cases, PaidPayoutCode, operator, auditID, now)
	})
	if err != nil {
		return SettledSpentPayout{}, err
	}
	return settled, nil
}

// A payout not yet broadcast is broadcast on the spender first: the lifecycle admits no shorter path.
func confirmOnSpender(tx *gorm.DB, withdrawalID uuid.UUID, payout spentPayout, spender uuid.UUID, txHash string,
	now time.Time,
) error {
	if payout.Status != "broadcast" {
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
			 WHERE id = ? AND status = ?`, txHash, now, now, withdrawalID, payout.Status)
		if moved.Error != nil {
			return fmt.Errorf("broadcast the payout on the transaction that paid it: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return fmt.Errorf("the payout changed while it was settled: %d withdrawal", moved.RowsAffected)
		}
	}
	if err := outbound.LinkWithdrawalLedgerRole(tx, "Bitcoin", withdrawalID, spender, payout.BlockchainID, now); err != nil {
		return err
	}
	confirmed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirmed', chain_transaction_id = ?, tx_hash = ?, completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'broadcast'`, spender, txHash, now, now, withdrawalID)
	if confirmed.Error != nil {
		return fmt.Errorf("confirm the payout on the transaction that paid it: %w", confirmed.Error)
	}
	if confirmed.RowsAffected != 1 {
		return fmt.Errorf("the payout changed while it was settled: %d withdrawal", confirmed.RowsAffected)
	}
	return nil
}

// Posts the paying transaction's movements at the treasury as the branch posts them, unless the ledger counts them
// already: posted (one posting an effect, by index), or at or below a Count's pin.
func postSpenderTreasuryMovement(tx *gorm.DB, spender uuid.UUID, operator string) (int64, error) {
	posted := tx.Exec(`
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id,
		       CASE WHEN effect.amount < 0 THEN 'debit' ELSE 'credit' END, abs(effect.amount),
		       CASE effect.kind WHEN 'fee' THEN 'network_fee' ELSE 'chain_effect' END, 'chain_effect', effect.id, ?,
		       COALESCE(event.event_time, clock_timestamp()), clock_timestamp()
		  FROM chain_transactions AS spender
		  JOIN chain_events AS event
		    ON event.chain_transaction_id = spender.id AND event.blockchain_id = spender.blockchain_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		  JOIN chain_signer_bindings AS treasury
		    ON treasury.blockchain_id = effect.blockchain_id AND treasury.main_address = effect.address
		  JOIN ledger_accounts AS account
		    ON account.blockchain_id = effect.blockchain_id AND account.chain_asset_id = effect.chain_asset_id
		 WHERE spender.id = ?
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND effect.wallet_id IS NULL AND effect.kind IN ('balance_delta', 'fee')
		   AND spender.inclusion_position > COALESCE((
		       SELECT max(pin.position) FROM treasury_counts AS pin
		        WHERE pin.blockchain_id = effect.blockchain_id AND pin.chain_asset_id = effect.chain_asset_id), -1)
		ON CONFLICT DO NOTHING`, operator, spender)
	if posted.Error != nil {
		return 0, fmt.Errorf("post the treasury movement of the transaction that paid the payout: %w", posted.Error)
	}
	return posted.RowsAffected, nil
}

func releaseSpentPayoutHolds(tx *gorm.DB, withdrawalID uuid.UUID, code, operator string, now time.Time) (int64, error) {
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?, terminal_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status = 'active'`, code, operator, now, now, withdrawalID)
	if released.Error != nil {
		return 0, fmt.Errorf("release the payout's holds: %w", released.Error)
	}
	if released.RowsAffected != 2 {
		return 0, fmt.Errorf("the payout changed while its holds went back: %d holds", released.RowsAffected)
	}
	return released.RowsAffected, nil
}

// Cancels its cases; its coins are spent, so reorged bytes can never land: their case ends and its freeze lifts.
func endSpentPayoutCases(
	tx *gorm.DB, withdrawalID uuid.UUID, cases []uuid.UUID, code, operator string, auditID uuid.UUID, now time.Time,
) error {
	if err := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'cancelled', next_attempt_at = NULL, resolution_code = ?, resolution_actor_id = ?,
		       resolution_audit_event_id = ?, resolved_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status IN ('pending','retry','operator_attention')`,
		code, operator, auditID, now, now, withdrawalID).Error; err != nil {
		return fmt.Errorf("cancel the payout's cases: %w", err)
	}
	if _, err := outbound.SupersedeReorgCase(tx, withdrawalID, outbound.Supersession{
		ActorType: models.AuditActorTypeAdminUser, Actor: operator, Code: code,
	}); err != nil {
		return err
	}
	if err := quarantine.End(tx, quarantine.Reconciliation, cases...); err != nil {
		return err
	}
	return quarantine.End(tx, quarantine.Payout, withdrawalID)
}

// The coins still reserved go back to the treasury; a reservation whose coins were all spent is consumed already.
func releaseSpentPayoutCoins(tx *gorm.DB, reservationID uuid.UUID, operator, code string) (int64, error) {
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
		 WHERE id = ? AND status = 'active'`, code, operator, reservationID).Error; err != nil {
		return 0, fmt.Errorf("release the payout's coin reservation: %w", err)
	}
	return coins.RowsAffected, nil
}
