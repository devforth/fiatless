package bitcoinoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Settlement runs in two phases. The confirmation worker materialises effects
// exactly once, at the transition to confirmed, and admits the treasury credit
// only if bitcoin_sweep_transaction_links already names its address; a later
// link leaves the ledger short by the swept amount, silently. So linking runs
// on detection and SettleSweep waits for confirmation. If this lane is down
// for that whole window the credit is still dropped (a confirmation-worker fix).

// LinkSweepTransaction records who owns the addresses in a broadcast
// consolidation, so canonical ingestion can attribute its treasury output.
// Idempotent: link rows are unique per (transaction, address).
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
		// 'detected' is the case that matters: by 'confirmed' the effects are final.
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

		// Visibility first: the confirmation worker's ownership query joins
		// project_chain_transactions, mirrored from this row.
		if err := tx.Exec(`
			INSERT INTO project_chain_transaction_roles (
				project_id, chain_transaction_id, blockchain_id, role, created_at)
			VALUES (?, ?, ?, 'sweep', clock_timestamp())
			ON CONFLICT DO NOTHING
		`, candidate.ProjectID, candidate.TransactionID,
			candidate.BlockchainID).Error; err != nil {
			return fmt.Errorf("grant Bitcoin sweep transaction visibility: %w", err)
		}

		// Source addresses come from the reservation's own coins, naming what this
		// lane committed to spend, not what a parsed input says.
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
			// A consolidation with no source addresses spent nothing.
			return fmt.Errorf(
				"%w: sweep run %s has no swept addresses", ErrSweepConflict, candidate.RunID)
		}

		rows := make([]map[string]any, 0, len(sources)+1)
		for _, address := range sources {
			if address == candidate.TreasuryAddress {
				// The selector excludes the treasury; a row that is both source and
				// treasury would break the one-treasury-row invariant.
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

// SettleSweep retires a consolidation whose coins the chain has taken. The
// UTXO ingester consumes the reservation when it marks the coins spent; this
// waits on that rather than on a txid, which is what survives a fee bump.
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

// SendSweep hands the exact signed bytes to a node and records what it said.
// PrepareSweep opened the attempt with the bytes, so the send is durable before
// it happens; the network call runs outside a transaction (a hanging node holds
// no row locks). A crash in between is what RecoverStrandedSweepSend reads.
func (s *Store) SendSweep(
	ctx context.Context,
	prepared PreparedSweep,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.RunID == uuid.Nil || prepared.AttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}

	outcome, providerReference, sendErr := send(ctx, prepared.SignedBytes())
	if sendErr != nil && outcome != SendRejected {
		// A transport failure never reached a decision; only a stated refusal rejects.
		outcome = SendAmbiguous
	}
	switch outcome {
	case SendAccepted, SendRejected, SendAmbiguous:
	default:
		outcome = SendAmbiguous
	}
	if outcome == SendAccepted && strings.TrimSpace(providerReference) == "" {
		// A node answering "already in the UTXO set" acknowledges without a txid,
		// and ck_bitcoin_sweep_broadcast_attempts_result requires one for an
		// accepted attempt. The txid is the identity of the bytes sent.
		providerReference = prepared.TxID
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return recordSweepOutcome(tx, prepared.AttemptID, prepared.AttemptToken,
			prepared.RunID, outcome, providerReference)
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// recordSweepOutcome closes one attempt and, on acceptance, moves its run.
func recordSweepOutcome(
	tx *gorm.DB,
	attemptID, attemptToken, runID uuid.UUID,
	outcome SendOutcome,
	providerReference string,
) error {
	safeCode := ""
	switch outcome {
	case SendRejected:
		safeCode = "node_rejected"
	case SendAmbiguous:
		safeCode = "send_outcome_unknown"
	}
	result := tx.Exec(`
		UPDATE bitcoin_sweep_broadcast_attempts
		   SET status = ?, provider_reference = NULLIF(?, ''),
		       safe_error_code = NULLIF(?, ''),
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND attempt_token = ? AND status = 'started'
	`, string(outcome), providerReference, safeCode, attemptID, attemptToken)
	if result.Error != nil {
		return fmt.Errorf("record the Bitcoin sweep send outcome: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrSweepConflict
	}
	if outcome != SendAccepted {
		// The coins stay held and the run stays in `signing`: the bytes may still
		// be in a mempool. ClaimSweep retries after the lease; adoption may overtake.
		return nil
	}
	moved := tx.Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'broadcast', lease_owner = NULL,
		       lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing'
	`, runID)
	if moved.Error != nil {
		return fmt.Errorf("mark the Bitcoin sweep broadcast: %w", moved.Error)
	}
	if moved.RowsAffected != 1 {
		return ErrSweepConflict
	}
	return nil
}

// RecoverStrandedSweepSend re-sends a consolidation whose worker died before
// recording the outcome; ErrNoSweepWork when nothing is stranded. It cannot
// re-sign: once the transaction confirms, validate_new_bitcoin_sweep_intent
// refuses a new intent. Re-sending identical bytes is safe: a node reports "in
// mempool" and "already mined" as acceptance.
func (s *Store) RecoverStrandedSweepSend(
	ctx context.Context,
	networkIDs []uuid.UUID,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil || len(networkIDs) == 0 {
		return "", ErrInvalidStore
	}
	var stranded struct {
		RunID        uuid.UUID `gorm:"column:run_id"`
		AttemptID    uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken uuid.UUID `gorm:"column:attempt_token"`
		TxID         string    `gorm:"column:txid"`
		Wire         []byte    `gorm:"column:signed_transaction_bytes"`
		Digest       []byte    `gorm:"column:signed_transaction_sha256"`
	}
	result := s.db.WithContext(ctx).Raw(`
		SELECT run.id AS run_id, attempt.id AS attempt_id, attempt.attempt_token,
		       intent.txid, intent.signed_transaction_bytes,
		       intent.signed_transaction_sha256
		  FROM bitcoin_sweep_runs AS run
		  JOIN bitcoin_sweep_broadcast_attempts AS attempt
		    ON attempt.run_id = run.id AND attempt.status = 'started'
		  JOIN bitcoin_sweep_intents AS intent
		    ON intent.id = attempt.sweep_intent_id
		 WHERE run.blockchain_id IN ?
		   AND run.status = 'signing'
		   AND run.lease_expires_at <= clock_timestamp()
		 ORDER BY run.lease_expires_at, run.id
		 LIMIT 1
	`, networkIDs).Scan(&stranded)
	if result.Error != nil {
		return "", fmt.Errorf("load a stranded Bitcoin consolidation send: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", ErrNoSweepWork
	}
	// The one path that reads the bytes back out of the database; check the digest.
	if digest := sha256.Sum256(stranded.Wire); !bytes.Equal(digest[:], stranded.Digest) {
		return "", fmt.Errorf(
			"%w: stored Bitcoin consolidation %s does not match its recorded digest",
			ErrSweepConflict, stranded.RunID)
	}
	return s.SendSweep(ctx, PreparedSweep{
		RunID: stranded.RunID, AttemptID: stranded.AttemptID,
		AttemptToken: stranded.AttemptToken, TxID: stranded.TxID,
		signedBytes: stranded.Wire,
	}, send)
}

// ErrNoSweepLanded is the adoption step's ordinary idle outcome.
var ErrNoSweepLanded = errors.New("no Bitcoin consolidation has a landed transaction to adopt")

// AdoptLandedSweep moves a consolidation onto the link-and-settle path when the
// chain shows the transaction it signed. A run stuck in `signing` has no other
// route once the transaction confirms (link and settle require `broadcast`),
// and without the link the treasury credit is lost permanently.
func (s *Store) AdoptLandedSweep(
	ctx context.Context, networkIDs []uuid.UUID,
) (uuid.UUID, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return uuid.Nil, ErrInvalidStore
	}
	var adopted uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			RunID    uuid.UUID `gorm:"column:run_id"`
			IntentID uuid.UUID `gorm:"column:intent_id"`
			TxID     string    `gorm:"column:txid"`
		}
		result := tx.Raw(`
			SELECT run.id AS run_id, intent.id AS intent_id, intent.txid
			  FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_sweep_intents AS intent
			    ON intent.run_id = run.id AND intent.blockchain_id = run.blockchain_id
			  -- The deployment's own ingested chain, not a node's assertion, and
			  -- 'detected' counts: waiting for confirmation would leave the run
			  -- claimable for a re-signing that cannot succeed.
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = intent.blockchain_id
			   AND landed.tx_hash = intent.txid
			   AND landed.state <> 'reverted'
			 WHERE run.blockchain_id IN ?
			   AND run.status = 'signing'
			   AND run.lease_expires_at <= clock_timestamp()
			 ORDER BY run.created_at
			 LIMIT 1
			   FOR UPDATE OF run SKIP LOCKED
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load a landed Bitcoin consolidation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNoSweepLanded
		}
		moved := tx.Exec(`
			UPDATE bitcoin_sweep_runs
			   SET status = 'broadcast', lease_owner = NULL,
			       lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing'
		`, row.RunID)
		if moved.Error != nil {
			return fmt.Errorf("adopt the landed Bitcoin consolidation: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrSweepConflict
		}
		// The chain has answered the question the open attempt was asking.
		closed := tx.Exec(`
			UPDATE bitcoin_sweep_broadcast_attempts
			   SET status = 'accepted', provider_reference = ?,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE sweep_intent_id = ? AND status = 'started'
		`, row.TxID, row.IntentID)
		if closed.Error != nil {
			return fmt.Errorf("close the adopted Bitcoin consolidation attempt: %w", closed.Error)
		}
		adopted = row.RunID
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return adopted, nil
}
