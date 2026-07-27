package bitcoinoutbound

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Settlement runs in two phases, and the split is not cosmetic.
//
// # Why linking cannot wait for confirmation
//
// The confirmation worker materialises a transaction's effects EXACTLY ONCE, at
// the detected/confirming → confirmed transition, and never revisits it. The
// treasury's credit is only admitted if bitcoin_sweep_transaction_links already
// names its address at that moment. Written afterwards, the link is useless: the
// credit was skipped and there is no second pass to pick it up, so the project's
// ledger stays short by the entire swept amount with nothing anywhere reporting
// an error.
//
// So LinkSweepTransaction runs as soon as the transaction is DETECTED — the
// same ordering the EVM sweep uses — and SettleSweep waits for confirmation to
// retire the coins.
//
// The residual risk is worth naming rather than hiding: if this lane is down for
// the whole window between detection and confirmation, the credit is still
// dropped. Making materialisation re-runnable would remove that, and it belongs
// in the shared confirmation worker rather than here.

// LinkSweepTransaction records who owns the addresses in a broadcast
// consolidation, so canonical ingestion can attribute its treasury output.
//
// Idempotent, and safe to call on every cycle: the link rows are unique per
// (transaction, address) and the visibility role is a primary-key upsert.
func (s *Store) LinkSweepTransaction(
	ctx context.Context, owner string, networkIDs []uuid.UUID,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			RunID           uuid.UUID `gorm:"column:run_id"`
			IntentID        uuid.UUID `gorm:"column:intent_id"`
			ProjectID       uuid.UUID `gorm:"column:project_id"`
			BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
			ReservationID   uuid.UUID `gorm:"column:reservation_id"`
			TransactionID   uuid.UUID `gorm:"column:transaction_id"`
			TxHash          string    `gorm:"column:tx_hash"`
			TreasuryAddress string    `gorm:"column:treasury_address"`
		}
		// 'detected' is included deliberately, and is the case that matters: by
		// 'confirmed' the effects have already been materialised and a link
		// written then would be too late.
		result := tx.Raw(`
			SELECT run.id AS run_id, intent.id AS intent_id, run.project_id,
			       run.blockchain_id, run.reservation_id, run.treasury_address,
			       transaction.id AS transaction_id, transaction.tx_hash
			  FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_sweep_intents AS intent
			    ON intent.run_id = run.id
			   AND intent.blockchain_id = run.blockchain_id
			  JOIN chain_transactions AS transaction
			    ON transaction.blockchain_id = run.blockchain_id
			   AND transaction.tx_hash = intent.txid
			 WHERE run.blockchain_id IN ?
			   AND run.status = 'broadcast'
			   AND transaction.state IN ('detected', 'confirming', 'confirmed')
			   AND NOT EXISTS (
			       SELECT 1 FROM bitcoin_sweep_transaction_links AS existing
			        WHERE existing.chain_transaction_id = transaction.id
			          AND existing.blockchain_id = transaction.blockchain_id
			   )
			 ORDER BY run.created_at
			 LIMIT 1
			   FOR UPDATE OF run SKIP LOCKED
		`, networkIDs).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find a Bitcoin sweep to link: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrSweepNotSettled
		}

		// Visibility first. The confirmation worker's ownership query joins
		// project_chain_transactions, so without this row the link would be read
		// and then discarded.
		if err := tx.Exec(`
			INSERT INTO project_chain_transaction_roles (
				project_id, chain_transaction_id, blockchain_id, role, created_at)
			VALUES (?, ?, ?, 'sweep', clock_timestamp())
			ON CONFLICT DO NOTHING
		`, candidate.ProjectID, candidate.TransactionID,
			candidate.BlockchainID).Error; err != nil {
			return fmt.Errorf("grant Bitcoin sweep transaction visibility: %w", err)
		}

		// The source addresses come from the reservation's own coins rather than
		// from the transaction, so they name what this lane COMMITTED to spend.
		// Reading them back off chain would let a mis-parsed input silently
		// change who the ledger thinks owns the money.
		var sources []string
		if err := tx.Raw(`
			SELECT DISTINCT address FROM bitcoin_utxos
			 WHERE blockchain_id = ?
			   AND (reserved_by_reservation_id = ? OR spent_by_txid = ?)
			 ORDER BY address
		`, candidate.BlockchainID, candidate.ReservationID,
			candidate.TxHash).Scan(&sources).Error; err != nil {
			return fmt.Errorf("load the swept addresses: %w", err)
		}
		if len(sources) == 0 {
			// A consolidation with no source addresses spent nothing. Writing a
			// treasury link for it would credit the project for a transaction it
			// did not fund.
			return fmt.Errorf(
				"%w: sweep run %s has no swept addresses", ErrSweepConflict, candidate.RunID)
		}

		rows := make([]map[string]any, 0, len(sources)+1)
		for _, address := range sources {
			if address == candidate.TreasuryAddress {
				// Cannot happen — the selector excludes the treasury — but a link
				// row that was both source and treasury would break the
				// one-treasury-row invariant, so it is refused rather than
				// deduplicated into silence.
				return fmt.Errorf(
					"%w: the treasury %s appears among the swept addresses",
					ErrSweepConflict, address)
			}
			rows = append(rows, sweepLinkRow(candidate.RunID, candidate.IntentID,
				candidate.TransactionID, candidate.ProjectID, candidate.BlockchainID,
				candidate.TxHash, address, false, owner))
		}
		rows = append(rows, sweepLinkRow(candidate.RunID, candidate.IntentID,
			candidate.TransactionID, candidate.ProjectID, candidate.BlockchainID,
			candidate.TxHash, candidate.TreasuryAddress, true, owner))

		if err := tx.Table("bitcoin_sweep_transaction_links").
			Create(rows).Error; err != nil {
			return fmt.Errorf("link the Bitcoin sweep transaction: %w", err)
		}
		return nil
	})
}

func sweepLinkRow(
	runID, intentID, transactionID, projectID, blockchainID uuid.UUID,
	txHash, address string, isTreasury bool, owner string,
) map[string]any {
	return map[string]any{
		"id": uuid.New(), "run_id": runID, "sweep_intent_id": intentID,
		"chain_transaction_id": transactionID, "project_id": projectID,
		"blockchain_id": blockchainID, "tx_hash": txHash, "address": address,
		"is_treasury": isTreasury, "linked_by": owner,
		"linked_at": gorm.Expr("clock_timestamp()"),
	}
}

// SettleSweep retires a consolidation whose coins the chain has taken.
//
// # It does not consume the reservation, and must not
//
// The UTXO ingester already does that, in the same write that marks the coins
// spent — a reservation whose coins are gone but which is still 'active' would
// be subtracted from every solvency read forever. Duplicating the consume here
// would race that write and fail the lease check, so this waits for it instead.
//
// Waiting on the RESERVATION rather than on a txid is also what makes this
// correct under a fee bump: a bump produces a different txid over the same
// coins, so the transaction that confirmed may not be the one last recorded —
// but it necessarily spent these outpoints, because nothing else could.
func (s *Store) SettleSweep(
	ctx context.Context, owner string, networkIDs []uuid.UUID,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" || len(networkIDs) == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			RunID         uuid.UUID `gorm:"column:run_id"`
			ReservationID uuid.UUID `gorm:"column:reservation_id"`
		}
		result := tx.Raw(`
			SELECT run.id AS run_id, run.reservation_id
			  FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_utxo_reservations AS reservation
			    ON reservation.id = run.reservation_id
			 WHERE run.blockchain_id IN ?
			   AND run.status = 'broadcast'
			   -- The ingester consumed it, which is the durable record that the
			   -- chain took these exact coins.
			   AND reservation.status = 'consumed'
			   -- The credit cannot be admitted without the link, so retiring the
			   -- run before it exists would close the only thing still reporting
			   -- the sweep as unfinished.
			   AND EXISTS (
			       SELECT 1 FROM bitcoin_sweep_transaction_links AS link
			        WHERE link.run_id = run.id AND link.is_treasury
			   )
			 ORDER BY run.created_at
			 LIMIT 1
			   FOR UPDATE OF run SKIP LOCKED
		`, networkIDs).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find a Bitcoin sweep to settle: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrSweepNotSettled
		}

		settled := tx.Exec(`
			UPDATE bitcoin_sweep_runs
			   SET status = 'confirmed', lease_owner = NULL,
			       lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'
		`, candidate.RunID)
		if settled.Error != nil {
			return fmt.Errorf("settle the Bitcoin sweep: %w", settled.Error)
		}
		if settled.RowsAffected != 1 {
			return ErrSweepConflict
		}
		return nil
	})
}

// MarkSweepBroadcast records that the signed bytes reached the network.
func (s *Store) MarkSweepBroadcast(ctx context.Context, prepared PreparedSweep) error {
	if s == nil || s.db == nil || ctx == nil || prepared.RunID == uuid.Nil {
		return ErrInvalidStore
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'broadcast', lease_owner = NULL,
		       lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing'
	`, prepared.RunID)
	if result.Error != nil {
		return fmt.Errorf("mark the Bitcoin sweep broadcast: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepConflict
	}
	return nil
}
