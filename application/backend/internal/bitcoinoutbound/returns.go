package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// A held payment the shop sent to an address goes there by a run of its own, over the payment's own coins.

var ErrReturnWaits = errors.New("the held payment may not leave its address now")

const heldCoinsNotAvailable = "coins_not_available"

// Ends the held payments whose run settled and opens a run for each one sent since, whatever the network's auto sweep
// and interval say.
func (s *Store) moveReturns(ctx context.Context, networkID uuid.UUID, owner string) error {
	db := s.db.WithContext(ctx)
	if err := retireExhaustedSweeps(db, networkID); err != nil {
		return err
	}
	return errors.Join(followReturns(db, networkID), openReturns(db, networkID, owner))
}

// Paid, or waiting for a new answer. A run that failed before the answer belongs to an earlier one.
func followReturns(db *gorm.DB, networkID uuid.UUID) error {
	var settled []struct {
		HoldID     uuid.UUID `gorm:"column:hold_id"`
		AnsweredAt time.Time `gorm:"column:answered_at"`
		Paid       bool      `gorm:"column:paid"`
		Code       string    `gorm:"column:code"`
	}
	if err := db.Raw(`
		SELECT hold.id AS hold_id, hold.answered_at, sent.status = 'confirmed' AS paid, COALESCE(sent.failure_code, '') AS code
		  FROM payment_holds AS hold
		 CROSS JOIN LATERAL (
		       SELECT run.status, run.failure_code, run.updated_at FROM bitcoin_sweep_runs AS run
		        WHERE run.payment_hold_id = hold.id ORDER BY run.created_at DESC LIMIT 1) AS sent
		 WHERE hold.blockchain_id = ? AND hold.status = 'sending' AND `+sqlfrag.NoRecoveryHold+`
		   AND (sent.status = 'confirmed' OR sent.status = 'failed' AND sent.updated_at >= hold.answered_at)`,
		networkID).Scan(&settled).Error; err != nil {
		return fmt.Errorf("follow the held Bitcoin payments sent to an address: %w", err)
	}
	var failed []error
	for _, send := range settled {
		var asked bool
		err := db.Transaction(func(tx *gorm.DB) (err error) {
			if send.Paid {
				return outbound.EndReturn(tx, send.HoldID)
			}
			asked, err = outbound.AskAgain(tx, send.HoldID, send.AnsweredAt, send.Code)
			return err
		})
		if err == nil && asked {
			applog.L().Warn("a held payment did not reach the address the shop named: it waits for a new answer",
				"network_id", networkID, "held_payment_id", send.HoldID, "reason", send.Code)
		}
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// The answer's row is locked to the commit, so the run pays the address it names. Not before the coin ingester read the
// payment's block: its coins would read as gone.
func openReturns(db *gorm.DB, networkID uuid.UUID, owner string) error {
	if err := db.Exec(`
		INSERT INTO bitcoin_sweep_runs (
			id, blockchain_id, chain_asset_id, status, treasury_address, payment_hold_id, next_attempt_at, created_by)
		SELECT gen_random_uuid(), answer.blockchain_id, answer.chain_asset_id, 'queued', answer.destination_address,
		       answer.id, clock_timestamp(), ?
		  FROM payment_holds AS answer
		 CROSS JOIN LATERAL (
		       SELECT state, inclusion_position FROM chain_transactions WHERE id = answer.chain_transaction_id
		       OFFSET 0) AS payment
		  JOIN bitcoin_utxo_ingestion_cursors AS cursor ON cursor.blockchain_id = answer.blockchain_id
		 WHERE answer.blockchain_id = ? AND answer.status = 'sending' AND `+sqlfrag.NoRecoveryHold+`
		   AND payment.state = 'confirmed' AND payment.inclusion_position < cursor.replay_position
		   AND NOT `+sqlfrag.AnotherPaymentWaits("answer.deposit_wallet_id")+`
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_sweep_runs AS run
		        WHERE run.payment_hold_id = answer.id
		          AND (run.status <> 'failed' OR run.updated_at >= answer.answered_at))
		 ORDER BY answer.id
		   FOR UPDATE OF answer
		ON CONFLICT DO NOTHING`, owner, networkID).Error; err != nil {
		return fmt.Errorf("open the runs of the held Bitcoin payments: %w", err)
	}
	return nil
}

// The coins a held payment's run may spend, read where they are signed.
func heldCoins(tx *gorm.DB, runID uuid.UUID) (*bitcoinutxo.HeldCoins, error) {
	var coins bitcoinutxo.HeldCoins
	result := tx.Raw(`
		SELECT payment.tx_hash, deposit.address
		  FROM bitcoin_sweep_runs AS run
		  JOIN payment_holds AS hold ON hold.id = run.payment_hold_id
		  JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
		  JOIN deposit_wallets AS deposit ON deposit.id = hold.deposit_wallet_id
		 WHERE run.id = ? AND `+sqlfrag.BitcoinReturnMayGo("run"), runID).Scan(&coins)
	if result.Error != nil {
		return nil, fmt.Errorf("ask whether the held Bitcoin payment may go: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return nil, ErrReturnWaits
	}
	return &coins, nil
}
