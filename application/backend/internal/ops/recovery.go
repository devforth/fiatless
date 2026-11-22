package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A point-in-time restore forgets the payouts sent and the deposit addresses handed out after its point; the chain
// keeps them. While a recovery is open (migration 106) no payout or sweep is claimed and no address handed out.

const (
	RecoveryCauseDeclared        = "declared"
	RecoveryCauseIdentityChanged = "database_identity_changed"
)

// Why a recovery door refused: Code is stable, Message names the cause and the next step.
type RecoveryRefusal struct {
	Code    string
	Message string
}

func (r *RecoveryRefusal) Error() string { return r.Code + ": " + r.Message }

const (
	RecoveryNotOpen            = "no_recovery_open"
	RecoveryAlreadyOpen        = "recovery_already_open"
	RecoveryTransferNotFound   = "transfer_not_found"
	RecoveryTransferNotUnknown = "transfer_not_unknown"
	RecoveryTransferPending    = "transfer_not_confirmed"
	RecoveryTransferPosted     = "transfer_already_posted"
	RecoveryTransferPaysPayout = "transfer_pays_a_restored_payout"
	RecoveryPayoutNotQueued    = "payout_not_queued"
	RecoveryPayoutHolds        = "payout_holds_its_own_send"
	RecoveryPayoutNotPaid      = "transfer_does_not_pay_the_payout"
	RecoveryTransferNotExact   = "transfer_moves_more_than_the_payout"
	RecoveryNoDepositAddresses = "network_hands_out_no_addresses"
	RecoveryFloorBelow         = "floor_below_what_was_issued"
	RecoveryNotSettled         = "recovery_not_settled"
	RecoveryTreasuryUnrecorded = "treasury_wallet_not_recorded"
	RecoveryScannerNotCurrent  = "scanner_not_current"
	RecoveryOldSendsUnstated   = "old_evm_sends_not_ruled_out"
)

var ErrInvalidRecovery = errors.New("invalid recovery request")

type RecoveryHold struct {
	ID              uuid.UUID `gorm:"column:id"`
	Cause           string    `gorm:"column:cause"`
	RestoredThrough time.Time `gorm:"column:restored_through"`
	OpenedBy        string    `gorm:"column:opened_by"`
	OpenReason      string    `gorm:"column:open_reason"`
	OpenedAt        time.Time `gorm:"column:opened_at"`
	AuditEventID    uuid.UUID `gorm:"column:open_audit_event_id"`
}

// Serializes the hold's doors: begin, accept and the startup guard alone; match, record and floor shared.
const recoveryLock = `hashtextextended('fiatless:recovery', 0)`

const openHoldSQL = `
	SELECT id, cause, restored_through, opened_by, open_reason, opened_at, open_audit_event_id
	  FROM recovery_holds WHERE accepted_at IS NULL`

func openHold(tx *gorm.DB, lock string) (*RecoveryHold, error) {
	var holds []RecoveryHold
	if err := tx.Raw(openHoldSQL + lock).Scan(&holds).Error; err != nil {
		return nil, fmt.Errorf("read the open recovery: %w", err)
	}
	if len(holds) == 0 {
		return nil, nil
	}
	return &holds[0], nil
}

type databaseIdentity struct {
	SystemIdentifier *string `gorm:"column:system_identifier"`
	Timeline         *int64  `gorm:"column:timeline"`
	// The api start that last recorded it: at or before any point the database is restored to.
	RecordedAt time.Time `gorm:"column:recorded_at"`
}

func (i databaseIdentity) String() string {
	if i.SystemIdentifier == nil || i.Timeline == nil {
		return "unreadable"
	}
	return fmt.Sprintf("cluster %s timeline %d", *i.SystemIdentifier, *i.Timeline)
}

func currentIdentity(tx *gorm.DB) (databaseIdentity, error) {
	var current databaseIdentity
	if err := tx.Raw(`SELECT system_identifier, timeline FROM public.database_identity_now()`).
		Scan(&current).Error; err != nil {
		return current, fmt.Errorf("read the database identity: %w", err)
	}
	return current, nil
}

// Records the cluster now serving; an unreadable one leaves the record as it was.
func recordIdentity(tx *gorm.DB, current databaseIdentity) error {
	if current.SystemIdentifier == nil || current.Timeline == nil {
		return nil
	}
	if err := tx.Exec(`
		INSERT INTO database_identities (system_identifier, timeline) VALUES (?, ?)
		ON CONFLICT (singleton) DO UPDATE
		   SET system_identifier = EXCLUDED.system_identifier, timeline = EXCLUDED.timeline,
		       recorded_at = clock_timestamp()`, *current.SystemIdentifier, *current.Timeline).Error; err != nil {
		return fmt.Errorf("record the database identity: %w", err)
	}
	return nil
}

// Opens the hold reaching back to through, or returns the one open.
func openRecoveryHold(
	tx *gorm.DB, cause string, through time.Time, actorType, actor, reason string, metadata map[string]any,
) (RecoveryHold, error) {
	if existing, err := openHold(tx, " FOR UPDATE"); err != nil || existing != nil {
		if existing == nil {
			return RecoveryHold{}, err
		}
		return *existing, nil
	}
	id := uuid.New()
	if metadata == nil {
		metadata = map[string]any{}
	}
	// A restore brings back the old process's lane health: its failure streaks are not this process's.
	cleared := tx.Exec(`UPDATE task_health SET consecutive_failures = 0 WHERE consecutive_failures > 0`)
	if cleared.Error != nil {
		return RecoveryHold{}, fmt.Errorf("clear the restored lanes' failure streaks: %w", cleared.Error)
	}
	metadata["task_failure_streaks_cleared"] = cleared.RowsAffected
	metadata["reason"], metadata["restored_through"] = reason, through.UTC().Format(time.RFC3339Nano)
	auditID, err := recordAuditTx(tx, auditEntry{
		ActorType: actorType, Operator: actor, Action: "recovery.opened",
		TargetType: "recovery_hold", TargetID: id.String(), After: map[string]any{"cause": cause}, Metadata: metadata,
	})
	if err != nil {
		return RecoveryHold{}, err
	}
	var hold RecoveryHold
	if err := tx.Raw(`
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, ?, ?, ?, ?, ?)
		RETURNING id, cause, restored_through, opened_by, open_reason, opened_at, open_audit_event_id`,
		id, cause, through, actor, reason, auditID).Scan(&hold).Error; err != nil {
		return RecoveryHold{}, fmt.Errorf("open the recovery: %w", err)
	}
	return hold, nil
}

// At api startup, before any lane: records the cluster's identity, and opens a recovery when it changed since it was
// recorded (a point-in-time restore, a restored dump, a failover). Returns the hold that is open, if any.
func GuardDatabaseIdentity(ctx context.Context, db *gorm.DB) (*RecoveryHold, error) {
	var held *RecoveryHold
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize the database identity check: %w", err)
		}
		current, err := currentIdentity(tx)
		if err != nil {
			return err
		}
		var recorded []databaseIdentity
		if err := tx.Raw(`SELECT system_identifier, timeline, recorded_at FROM database_identities`).
			Scan(&recorded).Error; err != nil {
			return fmt.Errorf("read the recorded database identity: %w", err)
		}
		if current.SystemIdentifier == nil {
			applog.L().Warn("the database does not say which cluster it is (pg_control_system or the WAL position " +
				"is unreadable), so a point-in-time restore will not hold payouts by itself: after any restore, run " +
				"fiatless recovery-begin before the api serves")
		} else if len(recorded) == 1 && current.String() != recorded[0].String() {
			// Back to the start that recorded the old cluster: a restored row, so at or before the recovery point.
			reason := fmt.Sprintf("the database changed from %s to %s: a restore or a failover", recorded[0], current)
			hold, err := openRecoveryHold(tx, RecoveryCauseIdentityChanged, recorded[0].RecordedAt, "system",
				"fiatless:startup", reason, map[string]any{"recorded": recorded[0].String(), "current": current.String()})
			if err != nil {
				return err
			}
			held = &hold
		}
		if held == nil {
			if held, err = openHold(tx, ""); err != nil {
				return err
			}
		}
		return recordIdentity(tx, current)
	})
	if err != nil {
		return nil, err
	}
	if held != nil {
		applog.L().Error("a point-in-time recovery holds every payout, sweep and new deposit address until an "+
			"operator accepts it: run fiatless recovery-status", "recovery_id", held.ID, "cause", held.Cause,
			"restored_through", held.RestoredThrough.UTC().Format(time.RFC3339))
	}
	return held, nil
}

type BeginRecoveryRequest struct {
	// The point the database was restored to, as the restore tool states it.
	RecoveryPoint time.Time
	Operator      string
	Reason        string
}

type BegunRecovery struct {
	Hold RecoveryHold
	// An open hold's reach moved back to the declared point.
	Widened      bool
	AuditEventID uuid.UUID
}

// recovery-begin: declares a restore. An open hold only widens, back to an earlier declared point.
func BeginRecovery(ctx context.Context, db *gorm.DB, request BeginRecoveryRequest) (BegunRecovery, error) {
	if db == nil || request.RecoveryPoint.IsZero() {
		return BegunRecovery{}, fmt.Errorf("%w: -recovery-point is required", ErrInvalidRecovery)
	}
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return BegunRecovery{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return BegunRecovery{}, err
	}
	var begun BegunRecovery
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize the recovery: %w", err)
		}
		var future bool
		if err := tx.Raw(`SELECT ?::timestamptz > clock_timestamp()`, request.RecoveryPoint).Scan(&future).Error; err != nil {
			return fmt.Errorf("read the database clock: %w", err)
		}
		if future {
			return fmt.Errorf("%w: -recovery-point is in the future by the database's clock", ErrInvalidRecovery)
		}
		existing, err := openHold(tx, " FOR UPDATE")
		if err != nil {
			return err
		}
		if existing != nil {
			if !request.RecoveryPoint.Before(existing.RestoredThrough) {
				return &RecoveryRefusal{Code: RecoveryAlreadyOpen, Message: fmt.Sprintf(
					"recovery %s is open since %s and already reaches back to %s; run fiatless recovery-status",
					existing.ID, existing.OpenedAt.UTC().Format(time.RFC3339),
					existing.RestoredThrough.UTC().Format(time.RFC3339))}
			}
			begun.AuditEventID, err = recordAuditTx(tx, auditEntry{
				Operator: operator, Action: "recovery.widened", TargetType: "recovery_hold",
				TargetID: existing.ID.String(),
				Before:   map[string]any{"restored_through": existing.RestoredThrough.UTC().Format(time.RFC3339Nano)},
				After:    map[string]any{"restored_through": request.RecoveryPoint.UTC().Format(time.RFC3339Nano)},
				Metadata: map[string]any{"reason": request.Reason},
			})
			if err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE recovery_holds SET restored_through = ? WHERE id = ? AND accepted_at IS NULL`,
				request.RecoveryPoint, existing.ID).Error; err != nil {
				return fmt.Errorf("widen the recovery: %w", err)
			}
			existing.RestoredThrough = request.RecoveryPoint
			begun.Hold, begun.Widened = *existing, true
		} else {
			hold, err := openRecoveryHold(tx, RecoveryCauseDeclared, request.RecoveryPoint, "admin_user", operator,
				request.Reason, nil)
			if err != nil {
				return err
			}
			begun.Hold, begun.AuditEventID = hold, hold.AuditEventID
		}
		current, err := currentIdentity(tx)
		if err != nil {
			return err
		}
		return recordIdentity(tx, current)
	})
	if err != nil {
		return BegunRecovery{}, err
	}
	return begun, nil
}

// An effect at the network's treasury (aliases effect, signer, runtime): EVM addresses compare folded, others exactly.
const effectAtTreasury = `CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
	          THEN lower(effect.address) = lower(signer.main_address) ELSE effect.address = signer.main_address END`

// The treasury's debits the restored database did not know: rows read since a margin before what it had read, named
// by no intent, sweep link, gap fill or payout link of ours. The margin may show older ones; nothing newer hides.
const unknownOutflowsSQL = `
	SELECT transaction.id AS transaction_id, transaction.blockchain_id, transaction.tx_hash, transaction.state,
	       transaction.inclusion_position, COALESCE(transaction.recipient_address, '') AS recipient,
	       COALESCE(decision.decision, '') AS decision, decision.withdrawal_id,
	       COALESCE(decided.actor_id, '') AS decided_by
	  FROM recovery_holds AS hold
	  JOIN chain_transactions AS transaction
	    ON transaction.created_at > hold.restored_through - interval '5 minutes'
	  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
	  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
	  LEFT JOIN recovery_outflow_decisions AS decision ON decision.chain_transaction_id = transaction.id
	  LEFT JOIN audit_events AS decided ON decided.id = decision.audit_event_id
	 WHERE hold.id = ?
	   AND transaction.state <> 'reverted'
	   -- Each probe by key alone: a network a caller joins or filters on let stale statistics AND the network's whole
	   -- event index into every transaction's probe.
	   AND EXISTS (
	       SELECT 1
	         FROM (SELECT event.id, event.blockchain_id, event.status FROM chain_events AS event
	                WHERE event.chain_transaction_id = transaction.id OFFSET 0) AS event
	        CROSS JOIN LATERAL (
	              SELECT effect.blockchain_id, effect.address, effect.amount FROM chain_effects AS effect
	               WHERE effect.event_id = event.id OFFSET 0) AS effect
	        WHERE event.blockchain_id = transaction.blockchain_id AND effect.blockchain_id = event.blockchain_id
	          AND event.status <> 'orphaned' AND effect.amount < 0 AND ` + effectAtTreasury + `)
	   AND NOT EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_transaction_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM evm_sweep_signed_transaction_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM evm_nonce_gap_fills AS fill
	                    WHERE fill.blockchain_id = transaction.blockchain_id AND fill.tx_hash = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM evm_sweep_transaction_links AS link WHERE link.chain_transaction_id = transaction.id)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_transaction_links AS link
	                    WHERE link.chain_transaction_id = transaction.id)
	   AND (decision.chain_transaction_id IS NOT NULL OR NOT EXISTS (
	       SELECT 1 FROM withdrawals AS linked WHERE linked.chain_transaction_id = transaction.id))`

type recoveryOutflow struct {
	TransactionID uuid.UUID  `gorm:"column:transaction_id"`
	BlockchainID  uuid.UUID  `gorm:"column:blockchain_id"`
	TxHash        string     `gorm:"column:tx_hash"`
	State         string     `gorm:"column:state"`
	Position      *int64     `gorm:"column:inclusion_position"`
	Recipient     string     `gorm:"column:recipient"`
	Decision      string     `gorm:"column:decision"`
	WithdrawalID  *uuid.UUID `gorm:"column:withdrawal_id"`
	DecidedBy     string     `gorm:"column:decided_by"`
}

// The undecided unknown transfer with this hash on this network, or a refusal naming why it is not one.
func findUnknownOutflow(tx *gorm.DB, hold RecoveryHold, blockchainID uuid.UUID, txHash string) (recoveryOutflow, error) {
	var found []recoveryOutflow
	if err := tx.Raw(`SELECT * FROM (`+unknownOutflowsSQL+`) AS outflow
		 WHERE outflow.blockchain_id = ? AND outflow.tx_hash IN (?, lower(?))`,
		hold.ID, blockchainID, txHash, txHash).Scan(&found).Error; err != nil {
		return recoveryOutflow{}, fmt.Errorf("find the transfer: %w", err)
	}
	if len(found) == 1 && found[0].Decision == "" {
		if found[0].State != "confirmed" {
			return recoveryOutflow{}, &RecoveryRefusal{Code: RecoveryTransferPending, Message: fmt.Sprintf(
				"transaction %s is %s; decide it once its network confirms it (recovery-status shows it)",
				found[0].TxHash, found[0].State)}
		}
		return found[0], nil
	}
	if len(found) == 1 {
		return recoveryOutflow{}, &RecoveryRefusal{Code: RecoveryTransferNotUnknown, Message: fmt.Sprintf(
			"transaction %s was already decided as %s by %s", found[0].TxHash, found[0].Decision, found[0].DecidedBy)}
	}
	var read int64
	if err := tx.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ? AND tx_hash IN (?, lower(?))`,
		blockchainID, txHash, txHash).Scan(&read).Error; err != nil {
		return recoveryOutflow{}, fmt.Errorf("find the transaction: %w", err)
	}
	if read == 0 {
		return recoveryOutflow{}, &RecoveryRefusal{Code: RecoveryTransferNotFound, Message: fmt.Sprintf(
			"the scanner has not read transaction %s on network %s: check the hash and the network, or wait for "+
				"the scanner to catch up", txHash, blockchainID)}
	}
	return recoveryOutflow{}, &RecoveryRefusal{Code: RecoveryTransferNotUnknown, Message: fmt.Sprintf(
		"transaction %s is not a treasury transfer the restored database did not know: a record of ours names it, "+
			"it moved nothing from the treasury, or it was read before the recovery point", txHash)}
}

// What the treasury lost in the transaction, per asset, as "-2.5 trx".
func treasuryLoss(tx *gorm.DB, transactionID uuid.UUID) ([]string, error) {
	var moved []string
	if err := tx.Raw(`
		SELECT trim_scale(sum(effect.amount))::text || ' ' || coin.code
		  FROM chain_transactions AS transaction
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
		  JOIN chain_events AS event
		    ON event.chain_transaction_id = transaction.id AND event.blockchain_id = transaction.blockchain_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = effect.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE transaction.id = ? AND event.status <> 'orphaned' AND `+effectAtTreasury+`
		 GROUP BY coin.code
		HAVING sum(effect.amount) < 0
		 ORDER BY coin.code`, transactionID).Scan(&moved).Error; err != nil {
		return nil, fmt.Errorf("read what the treasury lost: %w", err)
	}
	return moved, nil
}

// Whose coins other than the treasury's the transaction spent, as the ledger's fee fence reads them: a payout lane of
// ours spends the treasury's alone. Coins only: on an account chain a contract the payout paid may move money on.
func othersCoinsSpent(tx *gorm.DB, transactionID uuid.UUID) ([]string, error) {
	var others []string
	if err := tx.Raw(`
		SELECT DISTINCT effect.address
		  FROM chain_transactions AS transaction
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
		  JOIN chain_events AS event
		    ON event.chain_transaction_id = transaction.id AND event.blockchain_id = transaction.blockchain_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		 WHERE transaction.id = ? AND event.status = 'canonical' AND left(effect.effect_key, 3) = 'in:'
		   AND effect.amount < 0 AND NOT (`+effectAtTreasury+`)
		 ORDER BY 1`, transactionID).Scan(&others).Error; err != nil {
		return nil, fmt.Errorf("read whose coins the transfer spent: %w", err)
	}
	return others, nil
}

type paidPayout struct {
	ID uuid.UUID `gorm:"column:id"`
	// Set when it failed after the point the recovery reaches back to: its merchant was told nothing was sent.
	FailureCode string     `gorm:"column:failure_code"`
	FailedAt    *time.Time `gorm:"column:failed_at"`
}

func (p paidPayout) failure() string {
	return fmt.Sprintf("%s (%s at %s)", p.ID, p.FailureCode, stamp(*p.FailedAt))
}

// A recovery the api opened reaches back to its last start, before the point restored to: a payout that failed before
// the hold opened may be the old database's own failure, which nothing pays.
func (p paidPayout) failedBeforeTheHold(hold RecoveryHold) bool {
	return p.FailedAt != nil && hold.Cause == RecoveryCauseIdentityChanged && p.FailedAt.Before(hold.OpenedAt)
}

const unsureFailure = "if it failed after the point you restored to, it failed here and this transfer paid it " +
	"twice: keep the recovery open and call an engineer; if before, the old database failed it and this transfer " +
	"paid another payout"

// Restored payouts the transfer pays exactly (its asset, amount and destination, from the treasury): not yet final, or
// failed after the point the recovery reaches back to.
func payoutsPaidBy(tx *gorm.DB, hold RecoveryHold, transfer recoveryOutflow) ([]paidPayout, error) {
	var paid []paidPayout
	if err := tx.Raw(`
		SELECT withdrawal.id, COALESCE(withdrawal.failure_code, '') AS failure_code,
		       CASE withdrawal.status WHEN 'failed' THEN withdrawal.completed_at END AS failed_at
		  FROM withdrawals AS withdrawal
		 WHERE withdrawal.blockchain_id = ?
		   AND (withdrawal.status IN ('queued', 'signing', 'broadcast', 'confirming') OR
		        withdrawal.status = 'failed' AND withdrawal.completed_at >= ?)
		   AND public.withdrawal_transfer_movement(withdrawal.id, ?) = 'paid'
		 ORDER BY withdrawal.created_at, withdrawal.id`, transfer.BlockchainID, hold.RestoredThrough,
		transfer.TransactionID).Scan(&paid).Error; err != nil {
		return nil, fmt.Errorf("find the payouts the transfer pays: %w", err)
	}
	return paid, nil
}

// Each network as the open recovery shows it, for fail-payout and the accept alike: its live scanners whatever its
// family's state, those behind the recovery's first minutes, the payout lane's reading, any treasury nonce drift seen
// since the hold opened that no landed send explains, and whether it holds a payout not yet sent or not yet final. One
// ? for the hold.
var recoveryNetworksSQL = `
	SELECT blockchain.id AS blockchain_id, blockchain.name AS network, COALESCE(runtime.namespace, '') AS namespace,
	       family.is_active AS active, count(checkpoint.id) AS streams,
	       COALESCE(string_agg(checkpoint.stream, ', ' ORDER BY checkpoint.stream) FILTER (WHERE NOT COALESCE((` +
	sqlfrag.HealthyCheckpoint + `
	           AND tip.block_time >= hold.opened_at + interval '` + recoveryReadMargin + `'
	           AND ` + recoveryExpiryRead() + `), FALSE)), '') AS behind,
	       COALESCE(string_agg(checkpoint.stream, ', ' ORDER BY checkpoint.stream) FILTER (WHERE NOT COALESCE(
	           tip.block_time >= hold.opened_at + interval '` + recoveryReadMargin + `' + ` + recoverySweepWindow() + `,
	           FALSE)), '') AS sweeps_behind,
	       EXISTS (SELECT 1 FROM recovery_nonce_readings AS reading
	                WHERE reading.hold_id = hold.id AND reading.blockchain_id = blockchain.id) AS read,
	       COALESCE((SELECT string_agg('pending ' || drift.pending_nonce || ', next ' || drift.next_nonce, '; '
	                                   ORDER BY drift.address)
	                   FROM evm_treasury_nonce_drifts AS drift
	                  WHERE drift.blockchain_id = blockchain.id AND drift.observed_at > hold.opened_at
	                    -- Landed: a kept answer at a canonical block, which the scanner read, shows every nonce below
	                    -- the pending one taken, so each such send is listed or ours. Else one may still land.
	                    AND NOT EXISTS (
	                        SELECT 1 FROM evm_nonce_consumption_proofs AS proof
	                          JOIN chain_blocks AS block
	                            ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
	                           AND block.position = proof.block_position AND block.block_hash = proof.block_hash
	                           AND block.status = 'canonical'
	                         WHERE proof.blockchain_id = drift.blockchain_id AND proof.address = drift.address
	                           AND proof.account_nonce >= drift.pending_nonce
	                           AND NOT EXISTS (SELECT 1 FROM evm_nonce_proof_retirements AS retired
	                                            WHERE retired.proof_id = proof.id))), '') AS drift,
	       COALESCE(payouts.unsent, FALSE) AS unsent, payouts.blockchain_id IS NOT NULL AS unsettled
	  FROM recovery_holds AS hold
	 CROSS JOIN blockchains AS blockchain
	  JOIN chains AS family ON family.id = blockchain.chain_id
	  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = blockchain.id
	  LEFT JOIN chain_sync_checkpoints AS checkpoint
	    ON checkpoint.blockchain_id = blockchain.id AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
	  LEFT JOIN chain_blocks AS tip
	    ON tip.id = checkpoint.last_block_id AND tip.blockchain_id = checkpoint.blockchain_id
	  LEFT JOIN (
	      SELECT payout.blockchain_id,
	             bool_or(payout.status = 'queued' OR payout.status = 'signing' AND NOT EXISTS (
	                 SELECT 1 FROM signed_transaction_intents AS intent WHERE intent.withdrawal_id = payout.id)) AS unsent
	        FROM withdrawals AS payout
	       WHERE payout.status IN ('queued', 'signing', 'broadcast', 'confirming')
	       GROUP BY payout.blockchain_id) AS payouts ON payouts.blockchain_id = blockchain.id
	 WHERE hold.id = ?
	 GROUP BY hold.id, blockchain.id, runtime.namespace, family.is_active, payouts.blockchain_id, payouts.unsent`

// Namespaces whose sends expire by height: the newest blocks made after the margin that outlive any send signed before
// the opening (Solana's blockhash 150 blocks past its own, XRPL's LastLedgerSequence 20 ledgers; each plus one). Solana
// adds the 32 blocks its scanner may rewind (solanaruntime.MaxReorgDepthCeiling; importing it cycles).
var recoveryExpiryBlocks = map[string]int{"solana": 151 + 32, "xrpl": 21}

// The behind arm's height rule (aliases runtime, checkpoint, tip, hold), code constants only. Ten slots a block bound
// the read: unbounded, young statistics sorted every block; a skip rate past nine in ten only waits longer.
func recoveryExpiryRead() string {
	clause := "CASE COALESCE(runtime.namespace, '')"
	for _, namespace := range slices.Sorted(maps.Keys(recoveryExpiryBlocks)) {
		blocks := recoveryExpiryBlocks[namespace]
		clause += fmt.Sprintf(`
	           WHEN '%s' THEN (
	               SELECT count(*) FILTER (WHERE newest.block_time >= hold.opened_at + interval '%s')
	                 FROM (SELECT block.block_time FROM chain_blocks AS block
	                        WHERE block.blockchain_id = checkpoint.blockchain_id AND block.status = 'canonical'
	                          AND block.position <= tip.position AND block.position > tip.position - %d
	                        ORDER BY block.position DESC LIMIT %d) AS newest) = %d`,
			namespace, recoveryReadMargin, 10*blocks, blocks, blocks)
	}
	return clause + " ELSE TRUE END"
}

// Namespaces whose sweep legs outlive the margin by the clock (Tron's expire 30 minutes after signing): past the accept
// the sweep lane signs such a leg again, a gas top-up from the treasury among them, while the old one may still land.
var recoverySweepWindows = map[string]time.Duration{"tron": 30 * time.Minute}

// The network's sweep window past the margin (alias runtime) as an interval, zero where none is longer.
func recoverySweepWindow() string {
	clause := "CASE COALESCE(runtime.namespace, '')"
	for _, namespace := range slices.Sorted(maps.Keys(recoverySweepWindows)) {
		clause += fmt.Sprintf(" WHEN '%s' THEN interval '%d seconds'", namespace,
			int64(recoverySweepWindows[namespace].Seconds()))
	}
	return clause + " ELSE interval '0' END"
}

type recoveryNetwork struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Network      string    `gorm:"column:network"`
	Namespace    string    `gorm:"column:namespace"`
	Active       bool      `gorm:"column:active"`
	Streams      int64     `gorm:"column:streams"`
	Behind       string    `gorm:"column:behind"`
	SweepsBehind string    `gorm:"column:sweeps_behind"`
	Read         bool      `gorm:"column:read"`
	Drift        string    `gorm:"column:drift"`
	Unsent       bool      `gorm:"column:unsent"`
	Unsettled    bool      `gorm:"column:unsettled"`
}

// What a scanner of the network reads before the recovery counts the network read.
func (n recoveryNetwork) readWindow() string {
	window := "the blocks of the first " + recoveryReadMargin + " after the recovery opened"
	if blocks, ok := recoveryExpiryBlocks[n.Namespace]; ok {
		window += fmt.Sprintf(" and %d blocks made after them (a send there expires by height, not time: a "+
			"halted network holds this until it makes them)", blocks)
	}
	return window
}

// No scanner has shown the network's transfers since the point: one is behind, or none runs where a payout is not
// final. A family switched off still counts there: turned on after the accept, its lane would pay such a payout again.
func (n recoveryNetwork) unread() bool {
	return n.Behind != "" && (n.Active || n.Unsettled) || n.Streams == 0 && n.Unsettled
}

// Where sends never expire and a payout waits to be sent, a send of the old database may still land until the payout
// lane has read the network. A drift holds wherever it was seen: the lane reads every network while one is open.
func (n recoveryNetwork) sendMayLand() bool {
	_, reads := pendingSendReadings[n.Namespace]
	return reads && n.Unsent && !n.Read
}

// Why fail-payout must wait while a recovery is open, or nil: the old database may have paid the payout after the
// point, and failing it tells the merchant nothing was sent. The caller holds the recovery's lock, shared.
func failPayoutDuringRecovery(tx *gorm.DB, withdrawalID, blockchainID uuid.UUID) (*FailPayoutRefusal, error) {
	var held bool
	if err := tx.Raw(`SELECT public.recovery_hold_open()`).Scan(&held).Error; err != nil {
		return nil, fmt.Errorf("read the recovery hold: %w", err)
	}
	if !held {
		return nil, nil
	}
	hold, err := openHold(tx, "")
	if err != nil {
		return nil, err
	}
	if hold == nil {
		return &FailPayoutRefusal{Code: FailPayoutRecoveryUnsettled, Message: "the database is not the cluster this " +
			"deployment recorded (a restore or a failover), so the old one may have paid this payout: restart the api " +
			"or run recovery-begin to open the recovery, then follow recovery-status"}, nil
	}
	var rows []struct {
		Shown  recoveryNetwork `gorm:"embedded"`
		TxHash *string         `gorm:"column:tx_hash"`
		State  string          `gorm:"column:state"`
		Pays   bool            `gorm:"column:pays"`
	}
	// One statement, one snapshot: a transfer in a block the scanner has read commits with that block. OFFSET 0 keeps
	// the network out of the outflows' scan, where stale statistics read all its events per transaction.
	if err := tx.Raw(`
		WITH network AS (SELECT * FROM (`+recoveryNetworksSQL+`) AS network WHERE network.blockchain_id = ?)
		SELECT network.*, outflow.tx_hash, COALESCE(outflow.state, '') AS state,
		       COALESCE(public.withdrawal_transfer_movement(?, outflow.transaction_id) = 'paid', FALSE) AS pays
		  FROM network
		  LEFT JOIN (`+unknownOutflowsSQL+` OFFSET 0) AS outflow
		    ON outflow.blockchain_id = ? AND outflow.decision = ''
		 ORDER BY pays DESC, outflow.inclusion_position, outflow.tx_hash`,
		hold.ID, blockchainID, withdrawalID, hold.ID, blockchainID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read what the recovery shows of the payout's network: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("read what the recovery shows of the payout's network: no network %s", blockchainID)
	}
	first, network := rows[0], rows[0].Shown
	switch {
	case first.Pays:
		return &FailPayoutRefusal{Code: FailPayoutPaidAfterThePoint, Message: fmt.Sprintf(
			"transaction %s, a treasury transfer the restored database did not know, pays this payout exactly: the "+
				"old database paid it after the point. Settle it with recovery-match-payout -withdrawal %s -tx %s; "+
				"failing it would tell the merchant nothing was sent", *first.TxHash, withdrawalID, *first.TxHash)}, nil
	case network.unread():
		scanner := network.Network
		if network.Behind != "" {
			scanner += " (" + network.Behind + ")"
		}
		return &FailPayoutRefusal{Code: FailPayoutRecoveryUnsettled, Message: fmt.Sprintf(
			"the scanner of %s has not yet read %s, or does not run here, so a transfer the old database sent may "+
				"still pay this payout: fail it once that scanner has", scanner, network.readWindow())}, nil
	case network.Drift != "":
		return &FailPayoutRefusal{Code: FailPayoutRecoveryUnsettled, Message: fmt.Sprintf(
			"an EVM treasury transaction on %s is still pending (%s; TreasuryNonceDrift), and it may be the old "+
				"database's send of this payout: fail it once that transaction lands and recovery-status lists it, "+
				"or the payout lane reads it dropped", network.Network, network.Drift)}, nil
	case network.sendMayLand():
		return &FailPayoutRefusal{Code: FailPayoutRecoveryUnsettled, Message: "a send of the old database may still " +
			"wait in a mempool: " + fmt.Sprintf(pendingSendReadings[network.Namespace], network.Network)}, nil
	case first.TxHash != nil:
		return &FailPayoutRefusal{Code: FailPayoutRecoveryUnsettled, Message: fmt.Sprintf(
			"treasury transfer %s (%s), which the restored database did not know, is not yet decided and may be "+
				"this payout's: decide it as recovery-status lists it, then fail the payout",
			*first.TxHash, first.State)}, nil
	}
	return nil, nil
}

// Whether the transfer moved from the treasury exactly what settling the payout on it posts, per asset: the principal
// (none where the treasury issues the asset), and in the native coin the chain's fee plus the rent it charged a token
// payout. Bitcoin's coins in and change out net to that too; another sender's coins or a second transfer never do.
func transferMovesExactly(tx *gorm.DB, withdrawalID, transactionID uuid.UUID) (bool, error) {
	var exact bool
	if err := tx.Raw(`
		WITH payout AS (
		    SELECT withdrawal.chain_asset_id, native.id AS native_id, landed.fee,
		           CASE WHEN asset.identity ->> 'issuer' = signer.main_address THEN 0
		                ELSE withdrawal.amount END AS principal,
		           CASE WHEN withdrawal.chain_asset_id = native.id THEN 0
		                ELSE public.withdrawal_rent_charged(withdrawal.id, landed.id) END AS rent
		      FROM withdrawals AS withdrawal
		      JOIN chain_transactions AS landed ON landed.id = ? AND landed.blockchain_id = withdrawal.blockchain_id
		      JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		      JOIN chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
		      JOIN chain_assets AS native
		        ON native.blockchain_id = withdrawal.blockchain_id AND native.standard = 'native'
		     WHERE withdrawal.id = ? AND landed.fee IS NOT NULL
		), owed AS (
		    SELECT owing.asset, sum(owing.amount) AS amount
		      FROM (SELECT chain_asset_id AS asset, principal AS amount FROM payout
		            UNION ALL SELECT native_id, fee + rent FROM payout) AS owing
		     GROUP BY owing.asset
		), moved AS (
		    SELECT effect.chain_asset_id AS asset, sum(effect.amount) AS amount
		      FROM chain_events AS event
		      JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		      JOIN chain_signer_bindings AS signer ON signer.blockchain_id = event.blockchain_id
		      LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = event.blockchain_id
		     WHERE event.chain_transaction_id = ? AND event.status = 'canonical'
		       AND event.finality IN ('confirmed', 'finalized') AND effect.kind IN ('balance_delta', 'fee')
		       AND `+effectAtTreasury+`
		     GROUP BY effect.chain_asset_id
		)
		SELECT EXISTS (SELECT 1 FROM payout) AND NOT EXISTS (
		    SELECT 1 FROM owed FULL JOIN moved USING (asset)
		     WHERE COALESCE(moved.amount, 0) <> -COALESCE(owed.amount, 0))`,
		transactionID, withdrawalID, transactionID).Row().Scan(&exact); err != nil {
		return false, fmt.Errorf("compare what the transfer moved with the payout: %w", err)
	}
	return exact, nil
}

func holdForDoor(tx *gorm.DB) (RecoveryHold, error) {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + recoveryLock + `)`).Error; err != nil {
		return RecoveryHold{}, fmt.Errorf("serialize the recovery: %w", err)
	}
	hold, err := openHold(tx, " FOR SHARE")
	if err != nil {
		return RecoveryHold{}, err
	}
	if hold == nil {
		return RecoveryHold{}, &RecoveryRefusal{Code: RecoveryNotOpen, Message: "no recovery is open; " +
			"after a restore, recovery-begin opens one (the api opens one by itself when the database changed)"}
	}
	return *hold, nil
}

type MatchRecoveredPayoutRequest struct {
	WithdrawalID uuid.UUID
	TxHash       string
	Operator     string
	Reason       string
}

type MatchedPayout struct {
	WithdrawalID  uuid.UUID
	BlockchainID  uuid.UUID
	TransactionID uuid.UUID
	TxHash        string
	AuditEventID  uuid.UUID
}

// recovery-match-payout: a restored queued payout the chain shows paid by a transfer the restored database never
// recorded settles on that transfer, as its lane would have, and is never claimed again. Every family: the transfer
// must move from the treasury exactly what settling posts, the principal, its fee and any rent it charged.
func MatchRecoveredPayout(
	ctx context.Context, db *gorm.DB, request MatchRecoveredPayoutRequest,
) (MatchedPayout, error) {
	txHash := strings.TrimSpace(request.TxHash)
	if db == nil || request.WithdrawalID == uuid.Nil || txHash == "" {
		return MatchedPayout{}, fmt.Errorf("%w: -withdrawal and -tx are required", ErrInvalidRecovery)
	}
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return MatchedPayout{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return MatchedPayout{}, err
	}
	var matched MatchedPayout
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hold, err := holdForDoor(tx)
		if err != nil {
			return err
		}
		var payout struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Status       string    `gorm:"column:status"`
			Holding      bool      `gorm:"column:holding"`
		}
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.chain_asset_id, withdrawal.status,
			       EXISTS (SELECT 1 FROM withdrawal_reservations AS hold
			                WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS holding
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.id = ?
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		switch {
		case found.RowsAffected != 1:
			return fmt.Errorf("%w: no withdrawal %s", ErrInvalidRecovery, request.WithdrawalID)
		case payout.Status == "queued" && payout.Holding:
			// A Bitcoin payout queued between sends: its versions spend coins it holds and may still land.
			return &RecoveryRefusal{Code: RecoveryPayoutHolds, Message: "the payout still holds money for a " +
				"transaction it signed, which may land: its lane settles it on its own transaction, and a Bitcoin " +
				"payout whose coins another transaction spent and paid settles with settle-spent-payout; match only " +
				"a payout that holds nothing"}
		case payout.Status != "queued":
			return &RecoveryRefusal{Code: RecoveryPayoutNotQueued, Message: fmt.Sprintf(
				"the payout is %s; only a queued one is matched: a signing one returns to queued once its lease "+
					"runs out, and one that signed a transaction settles on it from the chain, or returns to queued "+
					"once the chain proves it absent", payout.Status)}
		}
		transfer, err := findUnknownOutflow(tx, hold, payout.BlockchainID, txHash)
		if err != nil {
			return err
		}
		var movement string
		var posted bool
		if err := tx.Raw(`
			SELECT COALESCE(public.withdrawal_transfer_movement(?, ?), 'no verdict'),
			       -- The treasury's side only: a customer address of ours that it paid had its credit posted.
			       EXISTS (SELECT 1 FROM chain_events AS event
			                 JOIN chain_effects AS effect
			                   ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
			                 JOIN chain_signer_bindings AS signer ON signer.blockchain_id = event.blockchain_id
			                 LEFT JOIN chain_runtime_identities AS runtime
			                   ON runtime.blockchain_id = event.blockchain_id
			                 JOIN project_asset_postings AS posting ON posting.chain_effect_id = effect.id
			                WHERE event.chain_transaction_id = ? AND `+effectAtTreasury+`)`,
			request.WithdrawalID, transfer.TransactionID, transfer.TransactionID).
			Row().Scan(&movement, &posted); err != nil {
			return fmt.Errorf("read what the transfer moved: %w", err)
		}
		if movement != "paid" {
			return &RecoveryRefusal{Code: RecoveryPayoutNotPaid, Message: fmt.Sprintf(
				"transaction %s does not pay this payout's asset, amount and destination from the treasury "+
					"(the chain shows %s)", transfer.TxHash, movement)}
		}
		if posted {
			return &RecoveryRefusal{Code: RecoveryTransferPosted, Message: fmt.Sprintf(
				"the ledger already posted transaction %s as the treasury's own movement (the recovery was declared "+
					"after the api read it), so settling the payout on it would post the money twice, and failing "+
					"it would tell the merchant nothing was sent: the recovery stays open until an engineer reverses "+
					"that posting, then match it", transfer.TxHash)}
		}
		// The ledger refuses such a Bitcoin fee too; named here, before anything is written.
		others, err := othersCoinsSpent(tx, transfer.TransactionID)
		if err != nil {
			return err
		}
		if len(others) > 0 {
			return &RecoveryRefusal{Code: RecoveryTransferNotExact, Message: fmt.Sprintf(
				"transaction %s also spent coins of %s, not the treasury's: a lane of ours spends the treasury's "+
					"alone, so it was paid by hand. Record it with recovery-record-outflow -pays-no-restored-payout, "+
					"then fail-payout this payout and tell the merchant it was paid by hand",
				transfer.TxHash, strings.Join(others, ", "))}
		}
		if exact, err := transferMovesExactly(tx, request.WithdrawalID, transfer.TransactionID); err != nil || !exact {
			if err != nil {
				return err
			}
			moved, err := treasuryLoss(tx, transfer.TransactionID)
			if err != nil {
				return err
			}
			return &RecoveryRefusal{Code: RecoveryTransferNotExact, Message: fmt.Sprintf(
				"transaction %s moved %s from the treasury, which is not exactly this payout's amount, its fee and "+
					"any rent it charged, as a lane of ours sends it: it paid something else too (a payment by "+
					"hand), so settling the payout on it would leave the books off custody. "+
					"Record it with recovery-record-outflow -pays-no-restored-payout, then fail-payout this payout "+
					"and tell the merchant it was paid by hand", transfer.TxHash, strings.Join(moved, ", "))}
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "withdrawal.recovery_matched", TargetType: "withdrawal",
			TargetID: request.WithdrawalID.String(), Before: map[string]any{"status": payout.Status},
			After: map[string]any{"status": "confirmed", "tx_hash": transfer.TxHash},
			Metadata: map[string]any{
				"reason": request.Reason, "recovery_id": hold.ID.String(),
				"blockchain_id":        payout.BlockchainID.String(),
				"chain_transaction_id": transfer.TransactionID.String(),
			},
		})
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO recovery_outflow_decisions (
				chain_transaction_id, blockchain_id, hold_id, decision, withdrawal_id, audit_event_id
			) VALUES (?, ?, ?, 'payout', ?, ?)`, transfer.TransactionID, payout.BlockchainID, hold.ID,
			request.WithdrawalID, auditID).Error; err != nil {
			return fmt.Errorf("record the decision: %w", err)
		}
		// The fence admits this claim alone, beside its decision; nothing is signed. A last attempt claimed before the
		// point and paid after it left every attempt spent: this claim takes one more.
		var claimed struct {
			Fence     int64     `gorm:"column:lease_fencing_token"`
			Attempts  int64     `gorm:"column:attempt_count"`
			ExpiresAt time.Time `gorm:"column:lease_expires_at"`
		}
		claim := tx.Raw(`
			UPDATE withdrawals
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '5 minutes',
			       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
			       max_attempts = GREATEST(max_attempts, attempt_count + 1),
			       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'
			RETURNING lease_fencing_token, attempt_count, lease_expires_at`, operator, request.WithdrawalID).
			Scan(&claimed)
		if claim.Error != nil {
			return fmt.Errorf("claim the payout: %w", claim.Error)
		}
		if claim.RowsAffected != 1 {
			return outbound.ErrStateConflict
		}
		if err := outbound.SettleRecovered(tx, outbound.Lease{
			WithdrawalID: request.WithdrawalID, BlockchainID: payout.BlockchainID, ChainAssetID: payout.ChainAssetID,
			Owner: operator, FencingToken: claimed.Fence, AttemptCount: claimed.Attempts,
			ExpiresAt: claimed.ExpiresAt,
		}, transfer.TransactionID); outbound.IsCheckpointUnavailable(err) {
			// The payout's holds take the reservation guard a claim takes: back-pressure, gone in seconds.
			return &RecoveryRefusal{Code: RecoveryScannerNotCurrent, Message: fmt.Sprintf(
				"the scanner of network %s is not within its confirmation count of its node right now (or reports an "+
					"error), and settling the payout takes the same holds a payout claim takes, which wait for it; "+
					"nothing was written: run this command again in a few seconds. If it keeps refusing, that scanner "+
					"is falling behind its node or failing: its checkpoint's scanner_lag and last_error say which",
				payout.BlockchainID)}
		} else if err != nil {
			return fmt.Errorf("settle the payout on transaction %s: %w", transfer.TxHash, err)
		}
		if err := quarantine.End(tx, quarantine.Payout, request.WithdrawalID); err != nil {
			return err
		}
		matched = MatchedPayout{
			WithdrawalID: request.WithdrawalID, BlockchainID: payout.BlockchainID,
			TransactionID: transfer.TransactionID, TxHash: transfer.TxHash, AuditEventID: auditID,
		}
		return nil
	})
	if err != nil {
		return MatchedPayout{}, err
	}
	return matched, nil
}

type RecordRecoveredOutflowRequest struct {
	BlockchainID uuid.UUID
	TxHash       string
	// The person's word that it paid none of the restored payouts it pays exactly (a later request with the same
	// destination and amount, say).
	PaysNoRestoredPayout bool
	Operator             string
	Reason               string
}

type RecordedOutflow struct {
	TransactionID uuid.UUID
	TxHash        string
	Moved         []string
	AuditEventID  uuid.UUID
}

// recovery-record-outflow: a treasury transfer the restored database did not know that settles no restored payout (a
// payout requested after the point, a gas top-up, a send by hand) is recorded as a treasury incident.
func RecordRecoveredOutflow(
	ctx context.Context, db *gorm.DB, request RecordRecoveredOutflowRequest,
) (RecordedOutflow, error) {
	txHash := strings.TrimSpace(request.TxHash)
	if db == nil || request.BlockchainID == uuid.Nil || txHash == "" {
		return RecordedOutflow{}, fmt.Errorf("%w: -chain and -tx are required", ErrInvalidRecovery)
	}
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return RecordedOutflow{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return RecordedOutflow{}, err
	}
	var recorded RecordedOutflow
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hold, err := holdForDoor(tx)
		if err != nil {
			return err
		}
		transfer, err := findUnknownOutflow(tx, hold, request.BlockchainID, txHash)
		if err != nil {
			return err
		}
		paid, err := payoutsPaidBy(tx, hold, transfer)
		if err != nil {
			return err
		}
		if len(paid) > 0 && !request.PaysNoRestoredPayout {
			var queued, failed, unsure []string
			for _, payout := range paid {
				switch {
				case payout.FailedAt == nil:
					queued = append(queued, payout.ID.String())
				case payout.failedBeforeTheHold(hold):
					unsure = append(unsure, payout.failure())
				default:
					failed = append(failed, payout.failure())
				}
			}
			var named []string
			if len(queued) > 0 {
				named = append(named, "restored payout "+strings.Join(queued, ", ")+" (match it with "+
					"recovery-match-payout)")
			}
			if len(failed) > 0 {
				named = append(named, "payout "+strings.Join(failed, ", ")+", which failed after the point this "+
					"recovery reaches back to (its merchant was told nothing was sent and has its amount back: if this "+
					"transfer paid it, it was paid twice, so keep the recovery open and call an engineer)")
			}
			if len(unsure) > 0 {
				named = append(named, "payout "+strings.Join(unsure, ", ")+", which failed before this recovery "+
					"opened and after the api start it reaches back to ("+unsureFailure+")")
			}
			return &RecoveryRefusal{Code: RecoveryTransferPaysPayout, Message: fmt.Sprintf(
				"transaction %s pays exactly %s. If you checked that it paid none of them, repeat with "+
					"-pays-no-restored-payout", transfer.TxHash, strings.Join(named, " and "))}
		}
		if recorded.Moved, err = treasuryLoss(tx, transfer.TransactionID); err != nil {
			return err
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "treasury.recovery_outflow_recorded", TargetType: "chain_transaction",
			TargetID: transfer.TransactionID.String(), After: map[string]any{"decision": "incident"},
			Metadata: map[string]any{
				"reason": request.Reason, "recovery_id": hold.ID.String(), "tx_hash": transfer.TxHash,
				"blockchain_id": request.BlockchainID.String(), "moved": recorded.Moved,
				"pays_no_restored_payout": request.PaysNoRestoredPayout,
			},
		})
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO recovery_outflow_decisions (
				chain_transaction_id, blockchain_id, hold_id, decision, audit_event_id
			) VALUES (?, ?, ?, 'incident', ?)`, transfer.TransactionID, request.BlockchainID, hold.ID, auditID).
			Error; err != nil {
			return fmt.Errorf("record the decision: %w", err)
		}
		// Per asset the treasury lost; the treasury branch raises the same row once the recovery is accepted.
		if err := tx.Exec(`
			INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			SELECT transaction.blockchain_id, transaction.id, treasury.id, effect.chain_asset_id, sum(effect.amount),
			       'outside_outflow'
			  FROM chain_transactions AS transaction
			  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
			  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
			  JOIN wallet_meta AS meta ON meta.blockchain_id = transaction.blockchain_id
			  JOIN wallets AS treasury
			    ON treasury.meta_id = meta.id AND treasury.index = 0
			   AND lower(treasury.address) = lower(signer.main_address)
			  JOIN chain_events AS event
			    ON event.chain_transaction_id = transaction.id AND event.blockchain_id = transaction.blockchain_id
			  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
			 WHERE transaction.id = ? AND event.status <> 'orphaned' AND `+effectAtTreasury+`
			 GROUP BY transaction.blockchain_id, transaction.id, treasury.id, effect.chain_asset_id
			HAVING sum(effect.amount) < 0
			ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING`, transfer.TransactionID).
			Error; err != nil {
			return fmt.Errorf("record the treasury incident: %w", err)
		}
		var raised bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM treasury_incidents
			WHERE chain_transaction_id = ? AND kind = 'outside_outflow')`, transfer.TransactionID).
			Scan(&raised).Error; err != nil {
			return fmt.Errorf("read the treasury incident: %w", err)
		}
		if !raised && len(recorded.Moved) > 0 {
			return &RecoveryRefusal{Code: RecoveryTreasuryUnrecorded, Message: fmt.Sprintf(
				"no wallets row at index 0 holds network %s's treasury address, the signer binding's main address, "+
					"so transaction %s cannot be recorded as its incident, and nothing was: recreate the api with the "+
					"network configured, which records its main wallet, then repeat", request.BlockchainID,
				transfer.TxHash)}
		}
		recorded.TransactionID, recorded.TxHash, recorded.AuditEventID = transfer.TransactionID, transfer.TxHash, auditID
		return nil
	})
	if err != nil {
		return RecordedOutflow{}, err
	}
	return recorded, nil
}

type SetRecoveryIndexFloorRequest struct {
	BlockchainID uuid.UUID
	// The highest deposit index handed out before the failure, from the old database, the logs or the merchants.
	Index    int64
	Operator string
	Reason   string
}

type RecoveryIndexFloor struct {
	BlockchainID      uuid.UUID
	RestoredLastIndex int64
	IndexFloor        int64
	AuditEventID      uuid.UUID
}

// recovery-index-floor: the next deposit address on the network is handed out above the floor, never again below it.
func SetRecoveryIndexFloor(
	ctx context.Context, db *gorm.DB, request SetRecoveryIndexFloorRequest,
) (RecoveryIndexFloor, error) {
	// The index column is a signed int; a non-hardened derivation index stays below 2^31 too.
	if db == nil || request.BlockchainID == uuid.Nil || request.Index < 0 || request.Index > math.MaxInt32 {
		return RecoveryIndexFloor{}, fmt.Errorf("%w: -chain and an -index from 0 to %d are required",
			ErrInvalidRecovery, math.MaxInt32)
	}
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return RecoveryIndexFloor{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return RecoveryIndexFloor{}, err
	}
	floor := RecoveryIndexFloor{BlockchainID: request.BlockchainID, IndexFloor: request.Index}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hold, err := holdForDoor(tx)
		if err != nil {
			return err
		}
		var issued []int64
		if err := tx.Raw(`SELECT last_index FROM wallet_meta WHERE blockchain_id = ? ORDER BY id FOR UPDATE`,
			request.BlockchainID).Scan(&issued).Error; err != nil {
			return fmt.Errorf("lock the network's deposit index: %w", err)
		}
		if len(issued) == 0 {
			return &RecoveryRefusal{Code: RecoveryNoDepositAddresses, Message: fmt.Sprintf(
				"network %s hands out no deposit addresses here: nothing to raise", request.BlockchainID)}
		}
		var restored []int64
		if err := tx.Raw(`SELECT restored_last_index FROM recovery_index_floors
			WHERE hold_id = ? AND blockchain_id = ? FOR UPDATE`, hold.ID, request.BlockchainID).
			Scan(&restored).Error; err != nil {
			return fmt.Errorf("read the network's floor: %w", err)
		}
		// An earlier floor already raised last_index, so it is the bound either way.
		current := slices.Max(issued)
		floor.RestoredLastIndex = current
		if len(restored) == 1 {
			floor.RestoredLastIndex = restored[0]
		}
		if request.Index < current {
			return &RecoveryRefusal{Code: RecoveryFloorBelow, Message: fmt.Sprintf(
				"index %d is below what this network has handed out or a floor already set; set -index %d or "+
					"higher (that index says nothing was handed out after the point)", request.Index, current)}
		}
		if floor.AuditEventID, err = recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "deposit_index.recovery_floor", TargetType: "blockchain",
			TargetID: request.BlockchainID.String(), Before: map[string]any{"last_index": current},
			After:    map[string]any{"last_index": request.Index},
			Metadata: map[string]any{"reason": request.Reason, "recovery_id": hold.ID.String()},
		}); err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE wallet_meta SET last_index = GREATEST(last_index, ?) WHERE blockchain_id = ?`,
			request.Index, request.BlockchainID).Error; err != nil {
			return fmt.Errorf("raise the deposit index: %w", err)
		}
		return tx.Exec(`
			INSERT INTO recovery_index_floors (hold_id, blockchain_id, restored_last_index, index_floor, audit_event_id)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (hold_id, blockchain_id) DO UPDATE
			   SET index_floor = EXCLUDED.index_floor, audit_event_id = EXCLUDED.audit_event_id,
			       set_at = clock_timestamp()`,
			hold.ID, request.BlockchainID, floor.RestoredLastIndex, request.Index, floor.AuditEventID).Error
	})
	if err != nil {
		return RecoveryIndexFloor{}, err
	}
	return floor, nil
}

// Past Tron's 60 s payout window (Solana's blocks and XRPL's ledgers are counted too, recoveryExpiryBlocks, and Tron's
// sweep legs, recoverySweepWindows): one signed before the restore has landed or never will. EVM and Bitcoin sends
// never expire: their lanes' readings decide.
const recoveryReadMargin = sqlfrag.RecoveryReadMargin

// Its treasuries' nonces are stated at the accept (OldEVMNonces).
const evmNamespace = "eip155"

// The families whose payout sends never expire, by namespace, and why a recovery there waits: the payout lane records
// in recovery_nonce_readings that none of the old database's sends is still pending.
var pendingSendReadings = map[string]string{
	evmNamespace: "the EVM payout lane has not yet checked the treasury nonce on %s since the recovery opened, and a " +
		"payout there is not yet sent: it checks it at every cycle while the recovery is open, with " +
		"EVM_OUTBOUND_ENABLED on and its node answering; a transaction still in the mempool keeps it waiting " +
		"(TreasuryNonceDrift)",
	"bip122": "the Bitcoin payout lane has not yet read the node's mempool for the treasury's coins on %s since the " +
		"recovery opened, and a payout there is not yet sent: it reads it with BITCOIN_OUTBOUND_ENABLED on once its " +
		"scanner has read past the recovery's first " + recoveryReadMargin + ", its UTXO ingester holds every " +
		"transaction of the network's addresses mined before then, and the treasury's history walk " +
		"owes no coin (recovery-status names what it still owes), from a node that answers " +
		"gettxspendingprevout (Bitcoin Core 24 or later, allowed by any rpcwhitelist; the api logs a refusal at " +
		"every cycle); a transaction the old database sent " +
		"still in the mempool keeps it waiting until it confirms (the api logs its txid), then decide it",
}

// What still keeps the hold open, one line each, empty when it may be accepted.
func recoveryBlockers(tx *gorm.DB, hold RecoveryHold) ([]string, error) {
	var blockers []string
	var networks []recoveryNetwork
	// A scan after the opening is not enough: a healthy scanner may still be the confirmation count behind its node.
	if err := tx.Raw(`SELECT * FROM (`+recoveryNetworksSQL+`) AS network ORDER BY network.network, network.blockchain_id`,
		hold.ID).Scan(&networks).Error; err != nil {
		return nil, fmt.Errorf("read the networks: %w", err)
	}
	for _, network := range networks {
		switch {
		case network.Behind == "" && network.SweepsBehind != "" && network.Active:
			// Only the accept: a payout's own send there lives no longer than the margin, so fail-payout does not wait.
			blockers = append(blockers, fmt.Sprintf("the scanner of %s (%s) has not yet read the blocks of the %d "+
				"minutes after the recovery's first %s, which a sweep leg the old database signed there lives: past the "+
				"accept the sweep lane signs such a leg again while the old one may still land, a gas top-up then "+
				"leaving the treasury twice, the first as an outflow the gateway did not make "+
				"(TreasuryOutflowNotByTheGateway): wait", network.Network, network.SweepsBehind,
				int64(recoverySweepWindows[network.Namespace].Minutes()), recoveryReadMargin))
		case !network.unread():
		case network.Streams == 0:
			blockers = append(blockers, "no scanner reads "+network.Network+", which holds a payout not yet final, so "+
				"a transfer sent before the restore cannot be listed: configure the network and recreate the api, "+
				"which runs its scanner (its payouts stay held until the accept; for a console-added EVM network, "+
				"first set chains.is_active back to true for its code evm-<chain id>)")
		case !network.Active:
			blockers = append(blockers, "the scanner of "+network.Network+" ("+network.Behind+") has not yet read "+
				network.readWindow()+", and its family is off while a payout there is not yet final, which its lane "+
				"pays once the family is on, whether the old database paid it or not: run the network until its "+
				"scanner has read them (a start that runs it turns the family on, except a console-added EVM "+
				"network's: set chains.is_active back to true for its code evm-<chain id> first, then recreate the api; "+
				"its payouts stay held until the accept)")
		default:
			blockers = append(blockers, "the scanner of "+network.Network+" ("+network.Behind+") has not yet read "+
				network.readWindow()+", so a transfer sent before the restore may not be listed yet: wait, or fix what "+
				"halts it")
		}
	}
	var undecided []struct {
		Name  string `gorm:"column:name"`
		Count int64  `gorm:"column:count"`
	}
	if err := tx.Raw(`
		SELECT blockchain.name, count(*) AS count
		  FROM (`+unknownOutflowsSQL+`) AS outflow
		  JOIN blockchains AS blockchain ON blockchain.id = outflow.blockchain_id
		 WHERE outflow.decision = ''
		 GROUP BY blockchain.name ORDER BY blockchain.name`, hold.ID).Scan(&undecided).Error; err != nil {
		return nil, fmt.Errorf("read the undecided transfers: %w", err)
	}
	for _, network := range undecided {
		blockers = append(blockers, fmt.Sprintf("%d treasury transfer(s) on %s the restored database did not know "+
			"are undecided: match each to the payout it paid (recovery-match-payout) or record it "+
			"(recovery-record-outflow)", network.Count, network.Name))
	}
	var floors []string
	if err := tx.Raw(`
		SELECT DISTINCT blockchain.name
		  FROM wallet_meta AS meta
		  JOIN blockchains AS blockchain ON blockchain.id = meta.blockchain_id
		 WHERE NOT EXISTS (SELECT 1 FROM recovery_index_floors AS floor
		                    WHERE floor.hold_id = ? AND floor.blockchain_id = meta.blockchain_id)
		 ORDER BY 1`, hold.ID).Scan(&floors).Error; err != nil {
		return nil, fmt.Errorf("read the deposit index floors: %w", err)
	}
	for _, network := range floors {
		blockers = append(blockers, "no deposit index floor is set on "+network+": recovery-index-floor with the "+
			"highest index handed out before the failure")
	}
	// A send that never expires: only its payout lane's reading shows none of the old database's still coming. A payout
	// with every attempt spent too: the reaper fails it as unsent once the recovery is accepted.
	for _, network := range networks {
		switch {
		case network.Drift != "":
			blockers = append(blockers, "an EVM treasury transaction is still pending ("+network.Network+": "+
				network.Drift+"; TreasuryNonceDrift), which may be a send of the old database, even for a payout "+
				"requested after the point: once it lands it is listed above, so decide it; the EVM payout lane reads "+
				"the nonce at every cycle while the recovery is open (EVM_OUTBOUND_ENABLED on, its node answering), "+
				"so one the nodes drop stops holding the recovery")
		case network.sendMayLand():
			blockers = append(blockers, fmt.Sprintf(pendingSendReadings[network.Namespace], network.Network))
		}
	}
	return blockers, nil
}

type AcceptRecoveryRequest struct {
	Operator string
	Reason   string
	// Per EVM network with a treasury, the highest nonce its treasury used as the old instance or an explorer shows it;
	// nil when it never sent.
	OldEVMNonces map[uuid.UUID]*uint64
}

// A send another node's mempool still holds passes the payout lane's clean reading: the accept takes the operator's
// statement of each EVM treasury's highest nonce, and waits until the gateway's cursor or a kept confirmed answer is past
// it. Returns the statements for the audit row.
func checkOldEVMNonces(tx *gorm.DB, stated map[uuid.UUID]*uint64) (map[string]string, error) {
	var treasuries []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Network      string    `gorm:"column:network"`
		Passed       uint64    `gorm:"column:passed"`
	}
	if err := tx.Raw(`
		SELECT network.id AS blockchain_id, network.name AS network,
		       GREATEST(COALESCE(state.next_nonce, 0), COALESCE((
		           SELECT max(proof.account_nonce)
		             FROM evm_nonce_consumption_proofs AS proof
		             JOIN chain_blocks AS block
		               ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
		              AND block.position = proof.block_position AND block.block_hash = proof.block_hash
		              AND block.status = 'canonical'
		            WHERE proof.blockchain_id = network.id AND proof.address = lower(signer.main_address)
		              AND NOT EXISTS (SELECT 1 FROM evm_nonce_proof_retirements AS retired
		                               WHERE retired.proof_id = proof.id)), 0)) AS passed
		  FROM chain_signer_bindings AS signer
		  JOIN blockchains AS network ON network.id = signer.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = network.id AND runtime.namespace = ?
		  LEFT JOIN evm_account_nonce_states AS state
		    ON state.blockchain_id = network.id AND state.address = lower(signer.main_address)
		 ORDER BY network.name, network.id`, evmNamespace).Scan(&treasuries).Error; err != nil {
		return nil, fmt.Errorf("read the EVM treasuries' nonces: %w", err)
	}
	recorded := make(map[string]string, len(treasuries))
	held := make(map[uuid.UUID]bool, len(treasuries))
	var refusals []string
	for _, treasury := range treasuries {
		held[treasury.BlockchainID] = true
		nonce, ok := stated[treasury.BlockchainID]
		switch {
		case !ok:
			refusals = append(refusals, fmt.Sprintf("no -old-evm-nonce %s=<n> states the highest nonce the %s "+
				"treasury used on the old instance or an explorer (none if it never sent): a send another node's "+
				"mempool still holds could land beside a new one", treasury.BlockchainID, treasury.Network))
		case nonce == nil:
			recorded[treasury.BlockchainID.String()] = "none"
		case treasury.Passed <= *nonce:
			refusals = append(refusals, fmt.Sprintf("the %s treasury's nonces below %d alone are this database's "+
				"own or proven taken, so nonce %d, stated used elsewhere, may still land beside a new send: wait until "+
				"it lands, then decide the transfer recovery-status lists", treasury.Network, treasury.Passed, *nonce))
		default:
			recorded[treasury.BlockchainID.String()] = fmt.Sprint(*nonce)
		}
	}
	var unknown []string
	for network := range stated {
		if !held[network] {
			unknown = append(unknown, fmt.Sprintf("-old-evm-nonce names %s, which holds no EVM treasury", network))
		}
	}
	slices.Sort(unknown)
	if refusals = append(refusals, unknown...); len(refusals) > 0 {
		return nil, &RecoveryRefusal{Code: RecoveryOldSendsUnstated, Message: "the recovery stays open:\n  - " +
			strings.Join(refusals, "\n  - ")}
	}
	return recorded, nil
}

// recovery-accept: closes the hold once every scanner of an active family, or of a network holding a payout not yet
// final, has read past its first minutes (and an active family's past its sweep legs' window, recoverySweepWindows),
// every unknown treasury transfer is decided, every network's deposit index
// floor is set and, where sends never expire (EVM, Bitcoin), the payout lane has read that none of the old database's
// is still pending: on EVM wherever a payout waits, and on every network where it saw one pending since the opening.
func AcceptRecovery(ctx context.Context, db *gorm.DB, request AcceptRecoveryRequest) (RecoveryHold, uuid.UUID, error) {
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return RecoveryHold{}, uuid.Nil, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return RecoveryHold{}, uuid.Nil, err
	}
	if db == nil {
		return RecoveryHold{}, uuid.Nil, ErrInvalidRecovery
	}
	var (
		accepted RecoveryHold
		auditID  uuid.UUID
	)
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize the recovery: %w", err)
		}
		hold, err := openHold(tx, " FOR UPDATE")
		if err != nil {
			return err
		}
		if hold == nil {
			return &RecoveryRefusal{Code: RecoveryNotOpen, Message: "no recovery is open"}
		}
		blockers, err := recoveryBlockers(tx, *hold)
		if err != nil {
			return err
		}
		if len(blockers) > 0 {
			return &RecoveryRefusal{Code: RecoveryNotSettled, Message: "the recovery stays open:\n  - " +
				strings.Join(blockers, "\n  - ")}
		}
		statements, err := checkOldEVMNonces(tx, request.OldEVMNonces)
		if err != nil {
			return err
		}
		if auditID, err = recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "recovery.accepted", TargetType: "recovery_hold", TargetID: hold.ID.String(),
			Before:   map[string]any{"cause": hold.Cause},
			Metadata: map[string]any{"reason": request.Reason, "old_evm_nonces": statements},
		}); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE recovery_holds
			   SET accepted_by = ?, accept_reason = ?, accept_audit_event_id = ?, accepted_at = clock_timestamp()
			 WHERE id = ? AND accepted_at IS NULL`, operator, request.Reason, auditID, hold.ID).Error; err != nil {
			return fmt.Errorf("accept the recovery: %w", err)
		}
		current, err := currentIdentity(tx)
		if err != nil {
			return err
		}
		accepted = *hold
		return recordIdentity(tx, current)
	})
	if err != nil {
		return RecoveryHold{}, uuid.Nil, err
	}
	return accepted, auditID, nil
}
