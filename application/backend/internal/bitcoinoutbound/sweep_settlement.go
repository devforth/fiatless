package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

// The addresses of our spent coins a transaction on chain (its id, as SQL) takes, as the chain names them: a coin keeps
// the first transaction that ever spent it, so past a reorg the recorded one can be another.
const coinsTaken = `
	SELECT coin.address
	  FROM (SELECT id, blockchain_id FROM chain_events
	         WHERE chain_transaction_id = %s AND status = 'canonical' OFFSET 0) AS event
	 CROSS JOIN LATERAL (
	       SELECT effect_key FROM chain_effects
	        WHERE event_id = event.id AND left(effect_key, 3) = 'in:' OFFSET 0) AS taken
	 CROSS JOIN LATERAL (
	       SELECT address, status FROM bitcoin_utxos
	        WHERE blockchain_id = event.blockchain_id AND txid = split_part(taken.effect_key, ':', 2)
	          AND vout::text = split_part(taken.effect_key, ':', 3) OFFSET 0) AS coin
	 WHERE coin.status = 'spent'`

// Lets the confirmation worker attribute the treasury output. Idempotent per (transaction, address).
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
			BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
			ReservationID   uuid.UUID `gorm:"column:reservation_id"`
			TransactionID   uuid.UUID `gorm:"column:transaction_id"`
			TxHash          string    `gorm:"column:tx_hash"`
			TreasuryAddress string    `gorm:"column:treasury_address"`
			Return          bool      `gorm:"column:return"`
		}
		result := tx.Raw(`
			SELECT run.id AS run_id, intent.id AS intent_id,
			       run.blockchain_id, run.reservation_id, run.treasury_address, run.payment_hold_id IS NOT NULL AS return,
			       transaction.id AS transaction_id, transaction.tx_hash
			  FROM bitcoin_sweep_runs AS run
			 -- Each step by key alone (OFFSET 0), the transaction as the first at or after its unique key: on stale
			 -- statistics plain joins read every settled consolidation.
			 CROSS JOIN LATERAL (
			       SELECT id, blockchain_id, txid FROM bitcoin_sweep_intents WHERE run_id = run.id OFFSET 0) AS intent
			 CROSS JOIN LATERAL (
			       SELECT id, blockchain_id, tx_hash, state FROM chain_transactions
			        WHERE (blockchain_id, tx_hash) >= (run.blockchain_id, intent.txid)
			        ORDER BY blockchain_id, tx_hash LIMIT 1) AS transaction
			 WHERE run.blockchain_id IN ? AND transaction.blockchain_id = run.blockchain_id
			   AND transaction.tx_hash = intent.txid
			   -- A run mid-resend or awaiting adoption links too: the credit posts only if the link came first.
			   AND run.status IN ('signing', 'broadcast', 'failed')
			   AND (run.status <> 'failed'
			        -- A retired run's version that landed anyway, once its spend is ingested and no live run signed it.
			        OR (EXISTS (`+fmt.Sprintf(coinsTaken, "transaction.id")+`)
			            OR EXISTS (
			                SELECT 1 FROM bitcoin_utxos AS coin
			                 WHERE coin.blockchain_id = run.blockchain_id AND coin.spent_by_txid = intent.txid))
			           AND NOT EXISTS (
			               SELECT 1 FROM bitcoin_sweep_intents AS twin
			                 JOIN bitcoin_sweep_runs AS live ON live.id = twin.run_id AND live.status <> 'failed'
			                WHERE twin.blockchain_id = intent.blockchain_id AND twin.txid = intent.txid))
			   AND transaction.state IN ('detected', 'confirming', 'confirmed')
			   AND NOT EXISTS (
			       SELECT 1 FROM bitcoin_sweep_transaction_links AS existing
			        WHERE existing.chain_transaction_id = transaction.id
			          AND existing.blockchain_id = transaction.blockchain_id
			       OFFSET 0)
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

		// Visibility first: the confirmation worker's ownership query reads ledger_chain_transaction_roles.
		if err := tx.Exec(`
			INSERT INTO ledger_chain_transaction_roles (
				chain_transaction_id, blockchain_id, role, created_at)
			VALUES (?, ?, 'sweep', clock_timestamp())
			ON CONFLICT DO NOTHING
		`, candidate.TransactionID,
			candidate.BlockchainID).Error; err != nil {
			return fmt.Errorf("grant Bitcoin sweep transaction visibility: %w", err)
		}

		// The reservation's coins, what this lane committed to spend, and those the chain says went: a retired run may hold none.
		var sources []string
		if err := tx.Raw(`
			SELECT address FROM bitcoin_utxos
			 WHERE blockchain_id = ?
			   AND (reserved_by_reservation_id = ? OR spent_by_reservation_id = ? OR spent_by_txid = ?)
			 UNION`+fmt.Sprintf(coinsTaken, "?")+`
			 ORDER BY address
		`, candidate.BlockchainID, candidate.ReservationID, candidate.ReservationID,
			candidate.TxHash, candidate.TransactionID).Scan(&sources).Error; err != nil {
			return fmt.Errorf("load the swept addresses: %w", err)
		}
		if len(sources) == 0 {
			return fmt.Errorf(
				"%w: sweep run %s has no swept addresses", ErrSweepConflict, candidate.RunID)
		}

		rows := make([]map[string]any, 0, len(sources)+1)
		for _, address := range sources {
			if address == candidate.TreasuryAddress {
				// A source that is also the treasury would break the one-treasury-row invariant.
				return fmt.Errorf(
					"%w: the treasury %s appears among the swept addresses",
					ErrSweepConflict, address)
			}
			rows = append(rows, sweepLinkRow(candidate.RunID, candidate.IntentID,
				candidate.TransactionID, candidate.BlockchainID,
				candidate.TxHash, address, false, owner))
		}
		// A held payment's run pays the shop's address: that money is not ours any more.
		if !candidate.Return {
			rows = append(rows, sweepLinkRow(candidate.RunID, candidate.IntentID,
				candidate.TransactionID, candidate.BlockchainID,
				candidate.TxHash, candidate.TreasuryAddress, true, owner))
		}

		if err := tx.Table("bitcoin_sweep_transaction_links").
			Create(rows).Error; err != nil {
			return fmt.Errorf("link the Bitcoin sweep transaction: %w", err)
		}
		return nil
	})
}

func sweepLinkRow(
	runID, intentID, transactionID, blockchainID uuid.UUID,
	txHash, address string, isTreasury bool, owner string,
) map[string]any {
	return map[string]any{
		"id": uuid.New(), "run_id": runID, "sweep_intent_id": intentID,
		"chain_transaction_id": transactionID,
		"blockchain_id":        blockchainID, "tx_hash": txHash, "address": address,
		"is_treasury": isTreasury, "linked_by": owner,
		"linked_at": gorm.Expr("clock_timestamp()"),
	}
}

// Waits on the consumed reservation, not a txid: that is what survives a fee bump.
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
			   -- And the linked version is what spent them: a reorged version's link outlives a malleated twin.
			   AND EXISTS (
			       SELECT 1 FROM bitcoin_sweep_transaction_links AS link
			        WHERE link.run_id = run.id AND (link.is_treasury OR run.payment_hold_id IS NOT NULL)
			          AND EXISTS (
			              SELECT 1 FROM bitcoin_utxos AS coin
			               WHERE coin.spent_by_reservation_id = run.reservation_id
			                 AND coin.spent_by_txid = link.tx_hash)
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

// Sends outside a transaction so a hanging node holds no row locks; PrepareSweep already persisted the attempt.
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
		// "Already in the UTXO set" echoes no txid, and ck_bitcoin_sweep_broadcast_attempts_result requires one.
		providerReference = prepared.TxID
	}
	safeCode := ""
	switch outcome {
	case SendRejected:
		safeCode = "node_rejected"
		var refusal *chainbitcoin.RPCError
		if errors.As(sendErr, &refusal) && refusal.Code == rpcInWarmup {
			safeCode = sweepNodeNotReady
		}
	case SendAmbiguous:
		safeCode = "send_outcome_unknown"
	}

	recordCtx, cancel := outbound.RecordContext(ctx)
	defer cancel()
	err := s.db.WithContext(recordCtx).Transaction(func(tx *gorm.DB) error {
		return recordSweepOutcome(tx, prepared.AttemptID, prepared.AttemptToken,
			prepared.RunID, outcome, providerReference, safeCode)
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// Refused, so no node holds the bytes, but back-pressure: the next claim spends no attempt.
const sweepNodeNotReady = "node_not_ready"

func recordSweepOutcome(
	tx *gorm.DB,
	attemptID, attemptToken, runID uuid.UUID,
	outcome SendOutcome,
	providerReference, safeCode string,
) error {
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
		// Coins stay held and the run stays `signing`: the bytes may still be in a mempool.
		return nil
	}
	moved := tx.Exec(`
		UPDATE bitcoin_sweep_runs
		   SET status = 'broadcast', lease_owner = NULL,
		       lease_acquired_at = NULL, lease_expires_at = NULL,
		       next_attempt_at = clock_timestamp() + make_interval(secs => ?),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing'
	`, sweepRebroadcastInterval.Seconds(), runID)
	if moved.Error != nil {
		return fmt.Errorf("mark the Bitcoin sweep broadcast: %w", moved.Error)
	}
	if moved.RowsAffected != 1 {
		return ErrSweepConflict
	}
	return nil
}

// Closed unknown before anything goes out again, so a late refusal can never sit over an acceptance.
func (s *Store) CloseStrandedSweepSends(ctx context.Context, networkIDs []uuid.UUID) (int64, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return 0, ErrInvalidStore
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE bitcoin_sweep_broadcast_attempts AS attempt
		   SET status = 'ambiguous', safe_error_code = 'send_outcome_unknown',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM bitcoin_sweep_runs AS run
		 WHERE attempt.run_id = run.id AND attempt.status = 'started'
		   AND run.blockchain_id IN ?
		   AND run.status = 'signing'
		   AND run.lease_expires_at <= clock_timestamp()
	`, networkIDs)
	if result.Error != nil {
		return 0, fmt.Errorf("close the stranded Bitcoin consolidation sends: %w", result.Error)
	}
	return result.RowsAffected, nil
}

var ErrNoSweepLanded = errors.New("no Bitcoin consolidation has a landed transaction to adopt")

// The only route from `signing` to `broadcast` once a version lands; settlement waits on it.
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

const (
	sweepCoinsSpentElsewhere = "coins_spent_elsewhere"
	sweepEverySendRefused    = "every_send_refused"
)

// Ends a run none of whose versions can land and gives its coins back; the release trigger re-checks the proof.
func (s *Store) RetireUnlandableSweep(
	ctx context.Context, networkIDs []uuid.UUID, owner string,
) (uuid.UUID, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 || strings.TrimSpace(owner) == "" {
		return uuid.Nil, ErrInvalidStore
	}
	var retired uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			RunID         uuid.UUID `gorm:"column:run_id"`
			ReservationID uuid.UUID `gorm:"column:reservation_id"`
			Conflicted    bool      `gorm:"column:conflicted"`
		}
		result := tx.Raw(`
			SELECT run.id AS run_id, run.reservation_id, proof.conflicted
			  FROM bitcoin_sweep_runs AS run
			 CROSS JOIN LATERAL (
			     SELECT
			         -- A coin every version spends went to another transaction.
			         EXISTS (
			             SELECT 1 FROM bitcoin_utxos AS coin
			              WHERE coin.spent_by_reservation_id = run.reservation_id
			                AND NOT EXISTS (
			                    SELECT 1 FROM bitcoin_sweep_intents AS version
			                     WHERE version.run_id = run.id
			                       AND version.txid = coin.spent_by_txid)
			         ) AS conflicted,
			         -- Every version was handed to a node and refused, so no node holds its bytes.
			         NOT EXISTS (
			             SELECT 1 FROM bitcoin_sweep_intents AS version
			              WHERE version.run_id = run.id
			                AND (NOT EXISTS (
			                         SELECT 1 FROM bitcoin_sweep_broadcast_attempts AS sent
			                          WHERE sent.sweep_intent_id = version.id)
			                     OR EXISTS (
			                         SELECT 1 FROM bitcoin_sweep_broadcast_attempts AS sent
			                          WHERE sent.sweep_intent_id = version.id
			                            AND sent.status <> 'rejected'))
			         ) AS refused
			 ) AS proof
			 WHERE run.blockchain_id IN ?
			   AND run.reservation_id IS NOT NULL
			   AND (run.status = 'broadcast' OR
			        (run.status = 'signing' AND run.lease_expires_at <= clock_timestamp()))
			   AND (proof.conflicted OR
			        (proof.refused AND run.status = 'signing' AND run.attempt_count >= run.max_attempts))
			 ORDER BY run.created_at
			 LIMIT 1
			   FOR UPDATE OF run SKIP LOCKED
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("find a Bitcoin consolidation that cannot land: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNoSweepWork
		}
		code := sweepEverySendRefused
		if row.Conflicted {
			code = sweepCoinsSpentElsewhere
		}

		if _, err := bitcoinutxo.ReleaseTx(tx, row.ReservationID, owner, code); err != nil {
			return fmt.Errorf("release the Bitcoin consolidation: %w", err)
		}
		failed := tx.Exec(`
			UPDATE bitcoin_sweep_runs
			   SET status = 'failed', failure_code = ?, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status IN ('signing', 'broadcast')
		`, code, row.RunID)
		if failed.Error != nil {
			return fmt.Errorf("retire the Bitcoin consolidation: %w", failed.Error)
		}
		if failed.RowsAffected != 1 {
			return ErrSweepConflict
		}
		retired = row.RunID
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return retired, nil
}
