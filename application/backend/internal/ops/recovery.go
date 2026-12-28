package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A point-in-time restore forgets the payouts sent and the deposit addresses handed out after its point; the chain
// keeps them. While a recovery is open no payout or sweep is claimed and no address handed out.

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
	RecoveryNotSettled         = "recovery_not_settled"
	RecoveryTreasuryUnrecorded = "treasury_wallet_not_recorded"
	RecoveryOldSendsUnstated   = "old_evm_sends_not_ruled_out"
	RecoveryFailedPayoutPaid   = "transfer_pays_a_failed_payout"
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

const recoveryLock = sqlfrag.RecoveryLock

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

// Opens the hold reaching back to through. One found open is the backup's own, or begun twice: its readings say nothing
// of this restore, so it closes as superseded and the new hold reaches back to the earlier point.
func openRecoveryHold(
	tx *gorm.DB, cause string, through time.Time, actorType, actor, reason string, metadata map[string]any,
) (begun BegunRecovery, err error) {
	superseded, err := openHold(tx, " FOR UPDATE")
	if err != nil {
		return BegunRecovery{}, err
	}
	begun.Superseded = superseded
	id := uuid.New()
	if superseded != nil {
		if _, err := recordAuditTx(tx, auditEntry{
			ActorType: actorType, Operator: actor, Action: "recovery.superseded", TargetType: "recovery_hold",
			TargetID: superseded.ID.String(), Metadata: map[string]any{"reason": reason, "superseded_by": id.String()},
		}); err != nil {
			return BegunRecovery{}, err
		}
		if err := tx.Exec(`UPDATE recovery_holds SET accepted_at = clock_timestamp() WHERE id = ?`,
			superseded.ID).Error; err != nil {
			return BegunRecovery{}, fmt.Errorf("close the superseded recovery: %w", err)
		}
		if superseded.RestoredThrough.Before(through) {
			through = superseded.RestoredThrough
		}
		// What the first one's reach means stays: which payouts marked failed count (paidFailedPayouts).
		cause = superseded.Cause
		reason += fmt.Sprintf(" (it found recovery %s open since %s and closed it)", superseded.ID,
			stamp(superseded.OpenedAt))
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	// A restore brings back the old process's lane health: its failure streaks are not this process's.
	cleared := tx.Exec(`UPDATE task_health SET consecutive_failures = 0 WHERE consecutive_failures > 0`)
	if cleared.Error != nil {
		return BegunRecovery{}, fmt.Errorf("clear the restored lanes' failure streaks: %w", cleared.Error)
	}
	metadata["task_failure_streaks_cleared"] = cleared.RowsAffected
	metadata["reason"], metadata["restored_through"] = reason, through.UTC().Format(time.RFC3339Nano)
	auditID, err := recordAuditTx(tx, auditEntry{
		ActorType: actorType, Operator: actor, Action: "recovery.opened",
		TargetType: "recovery_hold", TargetID: id.String(), After: map[string]any{"cause": cause}, Metadata: metadata,
	})
	if err != nil {
		return BegunRecovery{}, err
	}
	if err := tx.Raw(`
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, ?, ?, ?, ?, ?)
		RETURNING id, cause, restored_through, opened_by, open_reason, opened_at, open_audit_event_id`,
		id, cause, through, actor, reason, auditID).Scan(&begun.Hold).Error; err != nil {
		return BegunRecovery{}, fmt.Errorf("open the recovery: %w", err)
	}
	if superseded == nil {
		return begun, nil
	}
	// The hashes a Bitcoin lane saw may still land after a failover, or the restore of a copy taken since; a person who
	// begins again on the same cluster drops them.
	elsewhere, err := onAnotherCluster(tx)
	if err != nil {
		return BegunRecovery{}, err
	}
	if elsewhere {
		if err := tx.Exec(`
			INSERT INTO recovery_send_readings (hold_id, blockchain_id, seen_txids)
			SELECT ?, blockchain_id, seen_txids FROM recovery_send_readings
			 WHERE hold_id = ? AND seen_txids <> '{}'`, id, superseded.ID).Error; err != nil {
			return BegunRecovery{}, fmt.Errorf("keep the old transactions the closed recovery saw: %w", err)
		}
	} else if err := tx.Raw(`
		SELECT blockchain.name || ' ' || seen.txid
		  FROM recovery_send_readings AS reading
		  JOIN blockchains AS blockchain ON blockchain.id = reading.blockchain_id
		 CROSS JOIN unnest(reading.seen_txids) AS seen (txid)
		 WHERE reading.hold_id = ? ORDER BY 1`, superseded.ID).Scan(&begun.Forgotten).Error; err != nil {
		return BegunRecovery{}, fmt.Errorf("read the old transactions the closed recovery saw: %w", err)
	}
	return begun, nil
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
			begun, err := openRecoveryHold(tx, RecoveryCauseIdentityChanged, recorded[0].RecordedAt, "system",
				"fiatless:startup", reason, map[string]any{"recorded": recorded[0].String(), "current": current.String()})
			if err != nil {
				return err
			}
			held = &begun.Hold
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
			"restored_through", held.RestoredThrough.UTC().Format(time.RFC3339), "reason", held.OpenReason)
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
	// The recovery it found open and closed, if any.
	Superseded *RecoveryHold
	// The old database's transactions that one waited for and this one does not, each after its network's name.
	Forgotten []string
}

// recovery-begin: declares a restore.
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
		if begun, err = openRecoveryHold(tx, RecoveryCauseDeclared, request.RecoveryPoint, "admin_user", operator,
			request.Reason, nil); err != nil {
			return err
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

// The events and effects of the row aliased transaction, each probe by key alone: a network the query joins or filters
// on let stale statistics AND the network's whole event index into every transaction's probe.
const effectsByTheirKeys = `(SELECT event.id, event.blockchain_id, event.status FROM chain_events AS event
	                WHERE event.chain_transaction_id = transaction.id OFFSET 0) AS event
	        CROSS JOIN LATERAL (
	              SELECT effect.blockchain_id, effect.address, effect.amount, effect.chain_asset_id
	                FROM chain_effects AS effect
	               WHERE effect.event_id = event.id OFFSET 0) AS effect`

// The treasury's debits the restored database did not know: rows read since a margin before what it had read, named
// by no intent, sweep link, gap fill or payout link of ours. The margin may show older ones; nothing newer hides.
const unknownOutflowsSQL = `
	SELECT transaction.id AS transaction_id, transaction.blockchain_id, transaction.tx_hash, transaction.state,
	       transaction.inclusion_position, COALESCE(transaction.recipient_address, '') AS recipient
	  FROM recovery_holds AS hold
	  JOIN chain_transactions AS transaction
	    ON transaction.created_at > hold.restored_through - interval '5 minutes'
	  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
	  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
	 WHERE hold.id = ?
	   AND transaction.state <> 'reverted'
	   AND EXISTS (
	       SELECT 1
	         FROM ` + effectsByTheirKeys + `
	        WHERE event.blockchain_id = transaction.blockchain_id AND effect.blockchain_id = event.blockchain_id
	          AND event.status <> 'orphaned' AND effect.amount < 0 AND ` + effectAtTreasury + `)
	   AND NOT EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_transaction_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS intent
	                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM evm_nonce_gap_fills AS fill
	                    WHERE fill.blockchain_id = transaction.blockchain_id AND fill.tx_hash = transaction.tx_hash)
	   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_transaction_links AS link
	                    WHERE link.chain_transaction_id = transaction.id)
	   AND NOT EXISTS (SELECT 1 FROM withdrawals AS linked WHERE linked.chain_transaction_id = transaction.id)`

type recoveryOutflow struct {
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	Network       string    `gorm:"column:network"`
	TxHash        string    `gorm:"column:tx_hash"`
	State         string    `gorm:"column:state"`
	Position      *int64    `gorm:"column:inclusion_position"`
	Recipient     string    `gorm:"column:recipient"`
	// What the treasury lost, per asset.
	Moved []string `gorm:"-"`
}

// What the treasury lost in the transaction, per asset, as "-2.5 trx".
func treasuryLoss(tx *gorm.DB, transactionID uuid.UUID) ([]string, error) {
	var moved []string
	if err := tx.Raw(`
		SELECT trim_scale(sum(effect.amount))::text || ' ' || coin.code
		  FROM chain_transactions AS transaction
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
		 CROSS JOIN LATERAL `+effectsByTheirKeys+`
		  JOIN chain_assets AS asset ON asset.id = effect.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE transaction.id = ? AND event.blockchain_id = transaction.blockchain_id
		   AND effect.blockchain_id = event.blockchain_id AND event.status <> 'orphaned' AND `+effectAtTreasury+`
		 GROUP BY coin.code
		HAVING sum(effect.amount) < 0
		 ORDER BY coin.code`, transactionID).Scan(&moved).Error; err != nil {
		return nil, fmt.Errorf("read what the treasury lost: %w", err)
	}
	return moved, nil
}

// Each network as the open recovery shows it: its live scanners whatever its family's state, those behind the recovery's
// first minutes, whether the payout lane's reading counts and whether there is one, the old database's transactions it
// saw in a mempool that no block here holds, any treasury nonce drift seen since the hold opened that no landed send
// explains, and whether it holds a payout not yet sent, not yet final or any, a held Bitcoin payment's run too. One ? for
// the hold.
var recoveryNetworksSQL = `
	SELECT blockchain.id AS blockchain_id, blockchain.name AS network, COALESCE(runtime.namespace, '') AS namespace,
	       family.is_active AS active, count(checkpoint.id) AS streams,
	       COALESCE(string_agg(checkpoint.stream, ', ' ORDER BY checkpoint.stream) FILTER (WHERE NOT COALESCE((` +
	sqlfrag.HealthyCheckpoint + `
	           AND tip.block_time >= hold.opened_at + interval '` + recoveryReadMargin + `'
	           -- By the database clock too: the block times a node names may run ahead of it.
	           AND clock_timestamp() >= hold.opened_at + interval '` + recoveryReadMargin + `'
	           AND ` + recoveryExpiryRead() + `), FALSE)), '') AS behind,
	       EXISTS (SELECT 1 FROM recovery_send_readings AS reading
	                WHERE reading.hold_id = hold.id AND reading.blockchain_id = blockchain.id
	                  -- Bitcoin's reads a mempool at its node's tip: a send it did not see is listed above only once
	                  -- the scanner here holds that block, and may be back in the mempool once a reorg takes it.
	                  AND (runtime.namespace = '` + evmNamespace + `' OR EXISTS (
	                      SELECT 1 FROM chain_blocks AS block
	                       WHERE block.blockchain_id = reading.blockchain_id AND block.position = reading.tip_position
	                         AND block.block_hash = reading.tip_hash AND block.status = 'canonical'))) AS read,
	       EXISTS (SELECT 1 FROM recovery_send_readings AS reading
	                WHERE reading.hold_id = hold.id AND reading.blockchain_id = blockchain.id) AS asked,
	       COALESCE((SELECT string_agg(seen.txid, ', ' ORDER BY seen.txid)
	                   FROM recovery_send_readings AS reading
	                  CROSS JOIN unnest(reading.seen_txids) AS seen (txid)
	                  WHERE reading.hold_id = hold.id AND reading.blockchain_id = blockchain.id
	                    -- Landed: the schema keeps these two states to a canonical block.
	                    AND NOT EXISTS (
	                        SELECT 1 FROM chain_transactions AS landed
	                         WHERE landed.blockchain_id = blockchain.id AND landed.tx_hash = seen.txid
	                           AND landed.state IN ('confirming', 'confirmed'))), '') AS seen,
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
	                           AND proof.retired_at IS NULL)), '') AS drift,
	       COALESCE(payouts.unsent, FALSE) AS unsent, payouts.blockchain_id IS NOT NULL AS unsettled,
	       EXISTS (SELECT 1 FROM withdrawals AS payout
	                WHERE payout.blockchain_id = blockchain.id AND payout.kind = 'payout') OR
	       EXISTS (SELECT 1 FROM bitcoin_sweep_runs AS run
	                WHERE run.blockchain_id = blockchain.id AND run.payment_hold_id IS NOT NULL) AS payouts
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
	             bool_or(payout.status IN ('needs_approval', 'queued') OR payout.status = 'signing' AND NOT EXISTS (
	                 SELECT 1 FROM signed_transaction_intents AS intent WHERE intent.withdrawal_id = payout.id)) AS unsent
	        FROM withdrawals AS payout
	       WHERE payout.status IN ('needs_approval', 'queued', 'signing', 'broadcast', 'confirming')
	       GROUP BY payout.blockchain_id) AS payouts ON payouts.blockchain_id = blockchain.id
	 WHERE hold.id = ?
	 GROUP BY hold.id, blockchain.id, runtime.namespace, family.is_active, payouts.blockchain_id, payouts.unsent`

// Namespaces whose sends expire by height: the newest blocks made after the margin that outlive any send signed before
// the opening (Solana's blockhash 150 blocks past its own, XRPL's LastLedgerSequence 20 ledgers; each plus one). Solana
// adds the 32 blocks its scanner may rewind (solanaruntime.MaxReorgDepthCeiling; importing it cycles).
var recoveryExpiryBlocks = map[string]int{"solana": 151 + 32, "xrpl": 21}

// The behind arm's height rule (aliases runtime, checkpoint, tip, hold), code constants only. Ten slots a block bound
// the read: unbounded, young statistics sorted every block; a skip rate past nine in ten only waits longer. A block
// counts once both its time and the database's clock when it stored the block are past the margin: a node's times may
// run ahead.
func recoveryExpiryRead() string {
	var clause strings.Builder
	clause.WriteString("CASE COALESCE(runtime.namespace, '')")
	for _, namespace := range slices.Sorted(maps.Keys(recoveryExpiryBlocks)) {
		blocks := recoveryExpiryBlocks[namespace]
		fmt.Fprintf(&clause, `
	           WHEN '%[1]s' THEN (
	               SELECT count(*) FILTER (WHERE newest.block_time >= hold.opened_at + interval '%[2]s'
	                                         AND newest.created_at >= hold.opened_at + interval '%[2]s')
	                 FROM (SELECT block.block_time, block.created_at FROM chain_blocks AS block
	                        WHERE block.blockchain_id = checkpoint.blockchain_id AND block.status = 'canonical'
	                          AND block.position <= tip.position AND block.position > tip.position - %[3]d
	                        ORDER BY block.position DESC LIMIT %[4]d) AS newest) = %[4]d`,
			namespace, recoveryReadMargin, 10*blocks, blocks)
	}
	return clause.String() + " ELSE TRUE END"
}

type recoveryNetwork struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Network      string    `gorm:"column:network"`
	Namespace    string    `gorm:"column:namespace"`
	Active       bool      `gorm:"column:active"`
	Streams      int64     `gorm:"column:streams"`
	Behind       string    `gorm:"column:behind"`
	Read         bool      `gorm:"column:read"`
	Asked        bool      `gorm:"column:asked"`
	Seen         string    `gorm:"column:seen"`
	Drift        string    `gorm:"column:drift"`
	Unsent       bool      `gorm:"column:unsent"`
	Unsettled    bool      `gorm:"column:unsettled"`
	Payouts      bool      `gorm:"column:payouts"`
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
// lane has read the network. The backup may hold the payout sent as waiting for approval, or not at all: on EVM the
// operator's stated nonce answers for that, on Bitcoin only the reading, wherever a payout was ever asked for or the lane
// has a reading that does not count: a block the scanner has not read may have just taken such a send. One it saw holds
// until it lands, since a node may lose it, and a drift wherever it was seen: the lane reads every network while one is
// open.
func (n recoveryNetwork) sendMayLand() bool {
	_, reads := pendingSendReadings[n.Namespace]
	return n.Seen != "" ||
		reads && !n.Read && (n.Unsent || n.Asked || n.Namespace != evmNamespace && n.Active && n.Payouts)
}

// What sendMayLand waits for.
func (n recoveryNetwork) pendingSend() string {
	if n.Seen != "" {
		seen := fmt.Sprintf("the Bitcoin node of %s showed a transaction the old database sent in its mempool, and no "+
			"block the scanner here has read holds it: %s; it may still land, also when the node shows it no more, so "+
			"wait until it confirms; when no node or explorer has it any more, run recovery-begin again, which starts "+
			"the readings over", n.Network, n.Seen)
		if !n.Active || n.Streams == 0 {
			seen += ". The network does not run here: run it until its scanner has read the block that holds the transaction"
		}
		return seen
	}
	return fmt.Sprintf(pendingSendReadings[n.Namespace], n.Network)
}

// Past Tron's 60 s window, which its sweeps sign for too (Solana's blocks and XRPL's ledgers are counted too,
// recoveryExpiryBlocks): one signed before the restore has landed or never will. EVM and Bitcoin sends never expire:
// their lanes' readings decide.
const recoveryReadMargin = sqlfrag.RecoveryReadMargin

// Its treasuries' nonces are stated at the accept (OldEVMNonces).
const evmNamespace = "eip155"

const bitcoinNamespace = "bip122"

// The families whose payout sends never expire, by namespace, and why a recovery there waits: the payout lane records
// in recovery_send_readings that none of the old database's sends is still pending.
var pendingSendReadings = map[string]string{
	evmNamespace: "the EVM payout lane has not yet checked the treasury nonce on %s since the recovery opened, and a " +
		"payout there is not yet sent: it checks it at every cycle while the recovery is open, with " +
		"EVM_OUTBOUND_ENABLED on and its node answering; a transaction still in the mempool keeps it waiting " +
		"(TreasuryNonceDrift)",
	bitcoinNamespace: "the Bitcoin payout lane has not yet read the node's mempool for the coins of the treasury and of " +
		"the held payments on %s since the recovery opened, at a block its scanner here has read too: it reads it at every " +
		"cycle while the recovery is open, with BITCOIN_OUTBOUND_ENABLED on (right after a new block, wait for the " +
		"scanner), once its " +
		"scanner has read past the recovery's first " + recoveryReadMargin + ", its UTXO ingester holds every " +
		"transaction of the network's addresses mined before then, and the treasury's history walk " +
		"owes no coin (recovery-status names what it still owes), from a node that answers " +
		"gettxspendingprevout and getmempoolinfo (Bitcoin Core 24 or later, both allowed by any rpcwhitelist; the api " +
		"logs a refusal at every cycle) and has loaded its saved mempool",
}

// A failover while the api runs, or a restore nobody declared: what an open recovery shows is of the cluster before it.
func onAnotherCluster(tx *gorm.DB) (elsewhere bool, err error) {
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM database_identities AS recorded CROSS JOIN public.database_identity_now() AS current
		                WHERE (recorded.system_identifier, recorded.timeline)
		                      <> (current.system_identifier, current.timeline))`).Scan(&elsewhere).Error; err != nil {
		return false, fmt.Errorf("compare the database identity with the recorded one: %w", err)
	}
	return elsewhere, nil
}

type recoveryPlan struct {
	// What time or a node must still end before the accept, one line each.
	Waits []string
	// The transfers to record.
	Outflows []recoveryOutflow
	// The payouts marked failed that one of the outflows paid.
	PaidFailed []paidFailedPayout
	// The payouts that go to approval.
	Payouts []restoredPayout
	// The held payments on their way to a shop's address whose shop is asked again, and their unsent sends, which end.
	HeldPayments []restoredHeldPayment
	returns      []restoredPayout
}

// What recovery-status prints and recovery-accept does.
func planRecovery(tx *gorm.DB, hold RecoveryHold) (plan recoveryPlan, err error) {
	if plan.Waits, plan.Outflows, err = recoveryWaits(tx, hold); err != nil {
		return recoveryPlan{}, err
	}
	if plan.PaidFailed, err = paidFailedPayouts(tx, hold, plan.Outflows); err != nil {
		return recoveryPlan{}, err
	}
	payouts, err := restoredPayouts(tx)
	if err != nil {
		return recoveryPlan{}, err
	}
	held := map[string]int{}
	var ended []string
	for _, payout := range payouts {
		switch {
		case !payout.Ready:
			held[payout.Network]++
		case payout.Return:
			plan.returns, ended = append(plan.returns, payout), append(ended, payout.ID.String())
		default:
			plan.Payouts = append(plan.Payouts, payout)
		}
	}
	if err := tx.Raw(`
		SELECT hold.id, blockchain.name AS network, trim_scale(hold.amount)::text || ' ' || coin.code AS amount,
		       hold.destination_address, hold.answered_at
		  FROM payment_holds AS hold
		  JOIN blockchains AS blockchain ON blockchain.id = hold.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = hold.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE hold.status = 'sending' AND NOT EXISTS (
		       SELECT 1 FROM withdrawals AS sent
		        WHERE sent.payment_hold_id = hold.id AND sent.status <> 'failed' AND sent.id <> ALL(?::uuid[]))
		   -- A signed Bitcoin run stays: its lane sends the same bytes.
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_sweep_runs AS run
		        WHERE run.payment_hold_id = hold.id AND run.status <> 'failed' AND run.reservation_id IS NOT NULL)
		 ORDER BY blockchain.name, hold.answered_at, hold.id`, sqlfrag.TextArray(ended)).
		Scan(&plan.HeldPayments).Error; err != nil {
		return recoveryPlan{}, fmt.Errorf("read the held payments sent to an address: %w", err)
	}
	for _, network := range slices.Sorted(maps.Keys(held)) {
		plan.Waits = append(plan.Waits, fmt.Sprintf("%d payout(s) on %s signed a transaction that may still land, or "+
			"are still being sent: wait until each lands or its time to land has passed", held[network], network))
	}
	return plan, nil
}

// The transfers are read after the scanners' state, so a block committed in between hides none.
func recoveryWaits(tx *gorm.DB, hold RecoveryHold) (blockers []string, outflows []recoveryOutflow, err error) {
	elsewhere, err := onAnotherCluster(tx)
	if err != nil {
		return nil, nil, err
	}
	if elsewhere {
		blockers = append(blockers, "this recovery was opened on another cluster: run recovery-begin")
	}
	var networks []recoveryNetwork
	// A scan after the opening is not enough: a healthy scanner may still be the confirmation count behind its node.
	if err := tx.Raw(`SELECT * FROM (`+recoveryNetworksSQL+`) AS network ORDER BY network.network, network.blockchain_id`,
		hold.ID).Scan(&networks).Error; err != nil {
		return nil, nil, fmt.Errorf("read the networks: %w", err)
	}
	for _, network := range networks {
		switch {
		case !network.unread():
		case network.Streams == 0:
			blockers = append(blockers, "no scanner reads "+network.Network+", which holds a payout not yet final, so "+
				"a transfer sent before the restore cannot be listed: configure the network and recreate the api, "+
				"which runs its scanner (its payouts stay held until the accept)")
		case !network.Active:
			blockers = append(blockers, "the scanner of "+network.Network+" ("+network.Behind+") has not yet read "+
				network.readWindow()+", and its family is off while a payout there is not yet final, which its lane "+
				"pays once the family is on, whether the old database paid it or not: run the network until its "+
				"scanner has read them (a start that runs it turns the family on; its payouts stay held until the "+
				"accept)")
		default:
			blockers = append(blockers, "the scanner of "+network.Network+" ("+network.Behind+") has not yet read "+
				network.readWindow()+", so a transfer sent before the restore may not be listed yet: wait, or fix what "+
				"halts it")
		}
	}
	if err := tx.Raw(`
		SELECT outflow.*, blockchain.name AS network
		  FROM (`+unknownOutflowsSQL+` OFFSET 0) AS outflow
		  JOIN blockchains AS blockchain ON blockchain.id = outflow.blockchain_id
		 ORDER BY blockchain.name, outflow.inclusion_position, outflow.tx_hash`, hold.ID).Scan(&outflows).Error; err != nil {
		return nil, nil, fmt.Errorf("read the unknown transfers: %w", err)
	}
	for index := range outflows {
		outflow := &outflows[index]
		if outflow.Moved, err = treasuryLoss(tx, outflow.TransactionID); err != nil {
			return nil, nil, err
		}
		if outflow.State != "confirmed" {
			blockers = append(blockers, fmt.Sprintf("treasury transfer %s on %s, which the restored database did not "+
				"know, is not confirmed yet: wait until its network confirms it", outflow.TxHash, outflow.Network))
		}
	}
	// A send that never expires: only its payout lane's reading shows none of the old database's still coming. A payout
	// with every attempt spent too: the reaper fails it as unsent once the recovery is accepted.
	for _, network := range networks {
		switch {
		case network.Drift != "":
			blockers = append(blockers, "an EVM treasury transaction is still pending ("+network.Network+": "+
				network.Drift+"; TreasuryNonceDrift), which may be a send of the old database, even for a payout "+
				"requested after the point: wait until it lands; the EVM payout lane reads the nonce at every cycle "+
				"while the recovery is open (EVM_OUTBOUND_ENABLED on, its node answering), so one the nodes drop "+
				"stops holding the recovery")
		case network.sendMayLand():
			blockers = append(blockers, network.pendingSend())
		}
	}
	return blockers, outflows, nil
}

type paidFailedPayout struct {
	ID          uuid.UUID `gorm:"column:id"`
	ExternalID  string    `gorm:"column:external_id"`
	FailureCode string    `gorm:"column:failure_code"`
	FailedAt    time.Time `gorm:"column:failed_at"`
	TxHash      string    `gorm:"column:tx_hash"`
	Network     string    `gorm:"column:network"`
}

func (p paidFailedPayout) String() string {
	return fmt.Sprintf("payout %s (external_id %s) is marked failed (%s at %s), and transfer %s on %s, which the restored "+
		"database did not know, paid exactly it", p.ID, p.ExternalID, p.FailureCode, stamp(p.FailedAt), p.TxHash, p.Network)
}

// The payouts marked failed since the point that an unknown transfer paid: their merchants gave the money back, and the
// customers have it twice. A person who said of the transfer that it paid no payout has answered. A recovery the api
// opened reaches back to its last start, so there a payout that failed before the opening is the old database's own.
func paidFailedPayouts(tx *gorm.DB, hold RecoveryHold, outflows []recoveryOutflow) (paid []paidFailedPayout, err error) {
	since := hold.RestoredThrough
	if hold.Cause == RecoveryCauseIdentityChanged {
		since = hold.OpenedAt
	}
	transfers := make([]string, 0, len(outflows))
	for _, outflow := range outflows {
		transfers = append(transfers, outflow.TransactionID.String())
	}
	if err := tx.Raw(`
		WITH credited AS MATERIALIZED (
		    SELECT DISTINCT event.chain_transaction_id AS transfer_id, credit.chain_asset_id, credit.amount,
		           public.effect_address_spelling(runtime.namespace, credit.address) AS address
		      FROM chain_events AS event
		      JOIN chain_effects AS credit ON credit.event_id = event.id AND credit.blockchain_id = event.blockchain_id
		      LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = event.blockchain_id
		     WHERE event.chain_transaction_id = ANY(?::uuid[]) AND credit.amount > 0)
		SELECT payout.id, payout.external_id, payout.failure_code, payout.completed_at AS failed_at, transfer.tx_hash,
		       blockchain.name AS network
		  FROM withdrawals AS payout
		  JOIN blockchains AS blockchain ON blockchain.id = payout.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = payout.blockchain_id
		  -- What transaction_pays_payout asks at the least, joined first: it is too dear to ask of every pair.
		  JOIN credited ON credited.chain_asset_id = payout.chain_asset_id AND credited.amount = payout.amount
		               AND credited.address = public.effect_address_spelling(runtime.namespace, payout.destination_address)
		  JOIN chain_transactions AS transfer ON transfer.id = credited.transfer_id
		 WHERE payout.kind = 'payout' AND payout.status = 'failed' AND payout.completed_at >= ?
		   AND public.transaction_pays_payout(payout.id, transfer.id)
		   AND NOT EXISTS (
		       SELECT 1 FROM treasury_incidents AS answered
		        WHERE answered.chain_transaction_id = transfer.id AND answered.chain_asset_id = payout.chain_asset_id
		          AND answered.paid_no_payout)
		 ORDER BY payout.completed_at, payout.id, transfer.tx_hash`, sqlfrag.TextArray(transfers), since).
		Scan(&paid).Error; err != nil {
		return nil, fmt.Errorf("read the failed payouts a transfer paid: %w", err)
	}
	return paid, nil
}

// The merchant sees it: the page, the API and the webhook show why a payout waits.
const restoredPayoutReason = "a backup was restored, and the merchant must say whether this payout was already reported " +
	"paid or failed"

const (
	backupRestoredCode = "backup_restored"
	// The shop sees it: look on the chain for the address it named before it answers again.
	restoredHeldPaymentReason = "restored"
)

type restoredPayout struct {
	ID           uuid.UUID  `gorm:"column:id"`
	BlockchainID uuid.UUID  `gorm:"column:blockchain_id"`
	Network      string     `gorm:"column:network"`
	Status       string     `gorm:"column:status"`
	Amount       string     `gorm:"column:amount"`
	Destination  string     `gorm:"column:destination_address"`
	Reason       *string    `gorm:"column:approval_reason"`
	ApprovedBy   *string    `gorm:"column:approved_by"`
	ApprovedAt   *time.Time `gorm:"column:approved_at"`
	// No claim holds it and nothing it signed can land.
	Ready bool `gorm:"column:ready"`
	// A held payment on its way to the address its shop named.
	Return bool `gorm:"column:return"`
}

type restoredHeldPayment struct {
	ID          uuid.UUID `gorm:"column:id"`
	Network     string    `gorm:"column:network"`
	Amount      string    `gorm:"column:amount"`
	Destination string    `gorm:"column:destination_address"`
	AnsweredAt  time.Time `gorm:"column:answered_at"`
}

// Every merchant payout, and every held payment's send, not sent, but for one that signed where sends never expire (its
// lane sends the same bytes), one whose own transaction landed, and one a case already holds for a person.
func restoredPayouts(tx *gorm.DB) ([]restoredPayout, error) {
	var payouts []restoredPayout
	if err := tx.Raw(`
		SELECT payout.id, payout.blockchain_id, blockchain.name AS network, payout.status,
		       trim_scale(payout.amount)::text || ' ' || coin.code AS amount, payout.destination_address,
		       payout.approval_reason, payout.approved_by, payout.approved_at,
		       payout.payment_hold_id IS NOT NULL AS return,
		       payout.status = 'needs_approval' OR
		       COALESCE(payout.lease_expires_at <= clock_timestamp(), TRUE)
		       AND public.payout_can_land_no_more(payout.id) AS ready
		  FROM withdrawals AS payout
		  JOIN blockchains AS blockchain ON blockchain.id = payout.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = payout.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = payout.blockchain_id
		 WHERE (payout.kind = 'payout' OR payout.payment_hold_id IS NOT NULL)
		   AND (payout.status = 'needs_approval' AND payout.approval_reason <> ? OR
		        payout.status IN ('queued', 'signing', 'broadcast') AND `+outbound.NoOpenCase("payout")+`
		        AND NOT EXISTS (
		            SELECT 1 FROM signed_transaction_intents AS signed
		             WHERE signed.withdrawal_id = payout.id
		               AND (runtime.namespace IN ? OR `+outbound.OnChain("signed.blockchain_id", "signed.tx_hash")+`)))
		 ORDER BY blockchain.name, payout.created_at, payout.id`, restoredPayoutReason,
		slices.Collect(maps.Keys(pendingSendReadings))).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("read the restored payouts: %w", err)
	}
	return payouts, nil
}

type AcceptRecoveryRequest struct {
	Operator string
	Reason   string
	// Per EVM network with a treasury, the highest nonce of a transaction the old instance sent; nil when it never sent.
	OldEVMNonces map[uuid.UUID]*uint64
	// The payouts marked failed that a transfer paid and the operator tells the merchant of.
	PaidFailedPayouts []uuid.UUID
}

type AcceptedRecovery struct {
	Hold         RecoveryHold
	AuditEventID uuid.UUID
	Plan         recoveryPlan
	// The deposit counters it raised.
	Raised []RaisedNetwork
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
		              AND proof.retired_at IS NULL), 0)) AS passed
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
			refusals = append(refusals, fmt.Sprintf("no -old-evm-nonce %s=<n> states the highest nonce of a "+
				"transaction the old instance sent from the %s treasury, as an explorer or a still readable old database "+
				"shows it (none if it never sent; one only signed does not count): a send another node's mempool still "+
				"holds could land beside a new one", treasury.BlockchainID, treasury.Network))
		case nonce == nil:
			recorded[treasury.BlockchainID.String()] = "none"
		case treasury.Passed <= *nonce:
			refusals = append(refusals, fmt.Sprintf("the %s treasury's nonces below %d alone are this database's "+
				"own or proven taken, and nonce %d is stated sent. If an explorer shows that one in a block, the EVM "+
				"payout lane has still to read the treasury's nonce past it: keep EVM_OUTBOUND_ENABLED on and the node "+
				"answering, and run recovery-accept again in a few minutes. If it is pending, wait until it lands. Only "+
				"if no node or explorer shows it, state the highest one that was sent", treasury.Network,
				treasury.Passed, *nonce))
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

// recovery-accept: ends the recovery in one transaction, once nothing the old database sent can still land unseen. It
// records every transfer the restored database did not know as the treasury's outflow, which holds an equal payout, sends
// every payout not sent to approval, and moves the deposit counters past what the old database handed out.
func AcceptRecovery(ctx context.Context, db *gorm.DB, request AcceptRecoveryRequest) (AcceptedRecovery, error) {
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return AcceptedRecovery{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return AcceptedRecovery{}, err
	}
	if db == nil {
		return AcceptedRecovery{}, ErrInvalidRecovery
	}
	var accepted AcceptedRecovery
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize the recovery: %w", err)
		}
		hold, err := openHold(tx, " FOR UPDATE")
		if err != nil {
			return err
		}
		if hold == nil {
			return &RecoveryRefusal{Code: RecoveryNotOpen, Message: "no recovery is open; after a restore, " +
				"recovery-begin opens one (the api opens one by itself when the database changed)"}
		}
		// Before anything reads them, as a lane locks a payout before its holds, and a held payment before its send.
		if err := tx.Exec(`SELECT 1 FROM payment_holds WHERE status = 'sending' ORDER BY id FOR UPDATE`).Error; err != nil {
			return fmt.Errorf("lock the restored held payments: %w", err)
		}
		if err := tx.Exec(`
			SELECT 1 FROM withdrawals
			 WHERE (kind = 'payout' OR payment_hold_id IS NOT NULL)
			   AND status IN ('needs_approval', 'queued', 'signing', 'broadcast')
			 ORDER BY id FOR UPDATE`).Error; err != nil {
			return fmt.Errorf("lock the restored payouts: %w", err)
		}
		if err := tx.Exec(`
			SELECT 1 FROM bitcoin_sweep_runs
			 WHERE payment_hold_id IS NOT NULL AND status IN ('queued', 'signing') ORDER BY id FOR UPDATE`).Error; err != nil {
			return fmt.Errorf("lock the restored Bitcoin runs of held payments: %w", err)
		}
		plan, err := planRecovery(tx, *hold)
		if err != nil {
			return err
		}
		if len(plan.Waits) > 0 {
			return &RecoveryRefusal{Code: RecoveryNotSettled, Message: "the recovery stays open:\n  - " +
				strings.Join(plan.Waits, "\n  - ")}
		}
		statements, err := checkOldEVMNonces(tx, request.OldEVMNonces)
		if err != nil {
			return err
		}
		var unnamed []string
		for _, payout := range plan.PaidFailed {
			if !slices.Contains(request.PaidFailedPayouts, payout.ID) {
				unnamed = append(unnamed, payout.String()+": tell its merchant, then add -paid-failed-payout "+
					payout.ID.String())
			}
		}
		if len(unnamed) > 0 {
			return &RecoveryRefusal{Code: RecoveryFailedPayoutPaid, Message: "the recovery stays open, and nothing was " +
				"changed:\n  - " + strings.Join(unnamed, "\n  - ")}
		}
		metadata := map[string]any{"reason": request.Reason, "recovery_id": hold.ID.String()}
		if err := recordOutflows(tx, plan.Outflows, operator, metadata); err != nil {
			return err
		}
		for _, payout := range plan.Payouts {
			if err := payout.sendToApproval(tx, operator, metadata); err != nil {
				return err
			}
		}
		asked := []string{}
		for _, send := range plan.returns {
			if err := send.endUnsent(tx, operator); err != nil {
				return err
			}
		}
		if err := tx.Exec(`
			UPDATE bitcoin_sweep_runs
			   SET status = 'failed', failure_code = ?, next_attempt_at = NULL, lease_owner = NULL,
			       lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE payment_hold_id IS NOT NULL AND status IN ('queued', 'signing') AND reservation_id IS NULL`,
			backupRestoredCode).Error; err != nil {
			return fmt.Errorf("end the restored Bitcoin runs of held payments: %w", err)
		}
		for _, held := range plan.HeldPayments {
			if err := outbound.AskAgain(tx, held.ID, held.AnsweredAt, restoredHeldPaymentReason); err != nil {
				return err
			}
			asked = append(asked, held.ID.String())
		}
		if accepted.Raised, err = raiseRestoredIndexes(tx, operator, metadata); err != nil {
			return err
		}
		if accepted.AuditEventID, err = recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "recovery.accepted", TargetType: "recovery_hold", TargetID: hold.ID.String(),
			Before: map[string]any{"cause": hold.Cause},
			Metadata: map[string]any{
				"reason": request.Reason, "old_evm_nonces": statements, "paid_failed_payouts": request.PaidFailedPayouts,
				"transfers_recorded": len(plan.Outflows), "payouts_sent_to_approval": len(plan.Payouts),
				"held_payments_asked_again": asked,
			},
		}); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE recovery_holds SET accepted_at = clock_timestamp()
			 WHERE id = ? AND accepted_at IS NULL`, hold.ID).Error; err != nil {
			return fmt.Errorf("accept the recovery: %w", err)
		}
		current, err := currentIdentity(tx)
		if err != nil {
			return err
		}
		accepted.Hold, accepted.Plan = *hold, plan
		return recordIdentity(tx, current)
	})
	if err != nil {
		return AcceptedRecovery{}, err
	}
	return accepted, nil
}

// Records each transfer as a treasury outflow, per asset the treasury lost, acknowledged by who accepted: it holds an equal
// payout and raises no alert. The treasury branch raises such rows once the recovery is accepted. An asset of a transfer
// that has an incident keeps it: a person may have answered it.
func recordOutflows(tx *gorm.DB, outflows []recoveryOutflow, operator string, metadata map[string]any) error {
	for _, outflow := range outflows {
		recorded := tx.Exec(`
			INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind,
			       acknowledged_at, acknowledged_by, acknowledgement_reason)
			SELECT transaction.blockchain_id, transaction.id, treasury.id, effect.chain_asset_id, sum(effect.amount),
			       'outside_outflow', clock_timestamp(), ?::text, ?::text
			  FROM chain_transactions AS transaction
			  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
			  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
			  JOIN wallet_meta AS meta ON meta.blockchain_id = transaction.blockchain_id
			  JOIN wallets AS treasury
			    ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
			   AND lower(treasury.address) = lower(signer.main_address)
			  JOIN chain_events AS event
			    ON event.chain_transaction_id = transaction.id AND event.blockchain_id = transaction.blockchain_id
			  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
			 WHERE transaction.id = ? AND event.status <> 'orphaned' AND `+effectAtTreasury+`
			   AND NOT EXISTS (
			       SELECT 1 FROM treasury_incidents AS raised
			        WHERE raised.chain_transaction_id = transaction.id AND raised.chain_asset_id = effect.chain_asset_id)
			 GROUP BY transaction.blockchain_id, transaction.id, treasury.id, effect.chain_asset_id
			HAVING sum(effect.amount) < 0`, operator, metadata["reason"], outflow.TransactionID)
		if recorded.Error != nil {
			return fmt.Errorf("record the treasury outflow: %w", recorded.Error)
		}
		if recorded.RowsAffected == 0 {
			var raised bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM treasury_incidents WHERE chain_transaction_id = ?)`,
				outflow.TransactionID).Scan(&raised).Error; err != nil {
				return fmt.Errorf("read the treasury incident: %w", err)
			}
			if raised || len(outflow.Moved) == 0 {
				continue
			}
			return &RecoveryRefusal{Code: RecoveryTreasuryUnrecorded, Message: fmt.Sprintf(
				"no wallets row at index 0 holds network %s's treasury address, the signer binding's main address, "+
					"so transaction %s cannot be recorded as its outflow, and nothing was changed: recreate the api with "+
					"the network configured, which records its main wallet, then repeat", outflow.BlockchainID,
				outflow.TxHash)}
		}
		row := maps.Clone(metadata)
		row["tx_hash"], row["blockchain_id"], row["moved"] = outflow.TxHash, outflow.BlockchainID.String(), outflow.Moved
		if _, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "treasury.recovery_outflow_recorded", TargetType: "chain_transaction",
			TargetID: outflow.TransactionID.String(), Metadata: row,
		}); err != nil {
			return err
		}
	}
	return nil
}

// The old database may have paid it or told its merchant that it failed, so a person decides before anything is sent.
func (payout restoredPayout) sendToApproval(tx *gorm.DB, operator string, metadata map[string]any) error {
	if _, err := recordAuditTx(tx, auditEntry{
		Operator: operator, Action: "withdrawal.sent_to_approval", TargetType: "withdrawal", TargetID: payout.ID.String(),
		Before: map[string]any{
			"status": payout.Status, "approval_reason": payout.Reason, "approved_by": payout.ApprovedBy,
			"approved_at": payout.ApprovedAt,
		},
		After: map[string]any{"status": "needs_approval", "approval_reason": restoredPayoutReason}, Metadata: metadata,
	}); err != nil {
		return err
	}
	if err := payout.letGo(tx, operator); err != nil {
		return err
	}
	// Its attempts cannot be taken back, so it gets as many again.
	if err := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'needs_approval', approval_reason = ?, approved_by = NULL, approved_at = NULL,
		       next_attempt_at = NULL, tx_hash = NULL, broadcast_at = NULL, last_error = NULL, last_error_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       max_attempts = max_attempts + attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, restoredPayoutReason, payout.ID).Error; err != nil {
		return fmt.Errorf("send payout %s to approval: %w", payout.ID, err)
	}
	return nil
}

// Its open send, which would keep it from being signed again (reject_second_live_send), and what it holds.
func (payout restoredPayout) letGo(tx *gorm.DB, operator string) error {
	if err := tx.Exec(`
		UPDATE outbound_broadcast_attempts
		   SET status = 'ambiguous', safe_error_code = 'send_outcome_unrecorded',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'started'`, payout.ID).Error; err != nil {
		return fmt.Errorf("close the sends of payout %s: %w", payout.ID, err)
	}
	_, err := outbound.ReleaseHolds(tx, payout.ID, operator, backupRestoredCode)
	return err
}

// A held payment's send that never left: the old database may have sent it, so its shop is asked again.
func (payout restoredPayout) endUnsent(tx *gorm.DB, operator string) error {
	if err := payout.letGo(tx, operator); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = 'a backup was restored before this was sent',
		       next_attempt_at = NULL, tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, backupRestoredCode, payout.ID).Error; err != nil {
		return fmt.Errorf("end the restored send %s of a held payment: %w", payout.ID, err)
	}
	return nil
}
