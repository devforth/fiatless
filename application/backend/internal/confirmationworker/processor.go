// Package confirmationworker advances confirmations from scanner checkpoints and posts or reverses exact project postings.
package confirmationworker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/confirmations"
	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrNoTransaction = errors.New("no chain transaction requires confirmation work")

type Processor struct {
	db       *gorm.DB
	workerID string
	// The deepest reorg the network's scanner follows: a Bitcoin custody reading sits below it.
	reorgDepth uint64
}

// Zero leaves a Bitcoin custody reading to the confirmation policy's count alone.
func (p *Processor) FollowReorgsTo(depth uint64) { p.reorgDepth = depth }

func NewProcessor(db *gorm.DB, workerID string) (*Processor, error) {
	workerID = strings.TrimSpace(workerID)
	if db == nil || workerID == "" || len(workerID) > 255 {
		return nil, errors.New("confirmation processor requires a database and canonical worker ID")
	}
	return &Processor{db: db, workerID: workerID}, nil
}

// The late-link search runs only when cursor work finds nothing, in its own transaction: it reads the whole chain's history.
func (p *Processor) ProcessNext(ctx context.Context, blockchainID uuid.UUID, checkpointStream string, skip ...uuid.UUID) error {
	if p == nil || p.db == nil || blockchainID == uuid.Nil || strings.TrimSpace(checkpointStream) == "" {
		return errors.New("invalid confirmation processing request")
	}
	var claimed uuid.UUID
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		checkpoint, err := loadCheckpoint(tx, blockchainID, checkpointStream)
		if err != nil {
			return err
		}
		continuousPosition, err := checkpoint.continuousPosition()
		if err != nil {
			return err
		}
		transaction, err := claimTransaction(tx, skip, cursorClaims(blockchainID, checkpoint, continuousPosition)...)
		if err != nil {
			return err
		}
		claimed = transaction.ID
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if transaction.State == models.ChainTransactionStateReverted {
			return p.ReverseReorgTx(ctx, tx, transaction.ID, now)
		}
		return p.advanceTx(ctx, tx, &transaction, checkpoint, continuousPosition, now)
	})
	if !errors.Is(err, ErrNoTransaction) {
		return decisionError(claimed, err)
	}
	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The treasury's claim last: reading its history cannot delay a late link or a late token admission.
		transaction, err := claimTransaction(tx, skip, lateLinkClaim(blockchainID), lateEventClaim(blockchainID),
			latePayoutClaim(blockchainID), lateTreasuryClaim(blockchainID))
		if err != nil {
			return err
		}
		claimed = transaction.ID
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := promoteLateEvents(tx, &transaction, now); err != nil {
			return err
		}
		return p.materializeConfirmedEffects(ctx, tx, &transaction, now)
	})
	if !errors.Is(err, ErrNoTransaction) {
		return decisionError(claimed, err)
	}
	// Last, so a catch-up never delays confirmations or late claims.
	opened, err := p.openTreasuryGate(ctx, blockchainID)
	if err != nil {
		return err
	}
	if opened {
		return nil
	}
	// Bookkeeping for Home and the Count, which evaluates again: it never fails the money lane, and idle stays idle.
	if err := treasurycustody.EvaluateDue(ctx, p.db, blockchainID, PostingPaths(), p.reorgDepth); err != nil {
		applog.L().Error("treasury custody evaluation failed",
			slog.String("blockchain_id", blockchainID.String()), slog.Any("err", err))
	}
	return ErrNoTransaction
}

// Finds confirmed txs that gained a provisional event at their inclusion block (late token admissions).
// Any owner: treasury effects have no wallet row. Promotion is not attribution; only owned effects post.
func lateEventClaim(blockchainID uuid.UUID) claim {
	return claim{
		sql: fmt.Sprintf(claimSelect, `
			state = 'confirmed' AND EXISTS (
				SELECT 1
				  FROM chain_events event
				 WHERE event.chain_transaction_id = chain_transactions.id
				   AND event.status = 'observed'
				   AND event.block_position = chain_transactions.inclusion_position
				   AND event.block_hash = chain_transactions.inclusion_block_hash
			)`),
		args: []any{blockchainID},
	}
}

// Announces once a payout's transaction the confirming step held or could not see; it reads the announcement's own key.
func latePayoutClaim(blockchainID uuid.UUID) claim {
	return claim{
		sql: fmt.Sprintf(claimSelect, `
			state = 'confirmed' AND id IN (
				SELECT landed.id
				  FROM signed_transaction_intents AS intent
				  JOIN chain_transactions AS landed
				    ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
				  JOIN project_chain_transaction_roles AS role ON role.chain_transaction_id = landed.id
				 WHERE intent.blockchain_id = ?
				   -- On Tron a transaction a deposit made the install's own, one it announced already (a revert), or a
				   -- payout to one of its customer addresses, which its transfer may have missed.
				   AND (intent.protocol = 'evm' OR (intent.protocol = 'tron' AND (role.role <> 'withdrawal' OR EXISTS (
				        SELECT 1 FROM outbox_events AS told
				         WHERE told.aggregate_type = 'chain_transaction' AND told.aggregate_id = landed.id::text) OR EXISTS (
				        SELECT 1 FROM withdrawals AS paid
				          JOIN deposit_wallets AS customer
				            ON customer.blockchain_id = paid.blockchain_id AND customer.address = paid.destination_address
				         WHERE paid.id = intent.withdrawal_id))))
			) AND NOT EXISTS (
				SELECT 1 FROM outbox_events AS announced
				 WHERE announced.deduplication_key = 'chain-transaction:' || chain_transactions.id::text ||
				       ':confirmed:' || chain_transactions.inclusion_block_hash ||
				       ':canonicality-generation:' || chain_transactions.canonicality_generation::text
			) AND NOT `+fmt.Sprintf(payoutHold, "chain_transactions")),
		args: []any{blockchainID, blockchainID},
	}
}

// An unadopted payout, or one settling a short or unclear transfer, holds its transaction's (%[1]s) confirmation.
const payoutHold = `EXISTS (
	SELECT 1 FROM signed_transaction_intents AS intent
	  JOIN withdrawals AS withdrawal
	    ON withdrawal.id = intent.withdrawal_id AND withdrawal.blockchain_id = intent.blockchain_id
	 WHERE intent.blockchain_id = %[1]s.blockchain_id AND intent.tx_hash = %[1]s.tx_hash
	   AND intent.protocol IN ('evm', 'tron')
	   AND (withdrawal.status IN ('queued', 'signing', 'broadcast') OR (withdrawal.status = 'confirming' AND
	        public.withdrawal_transfer_movement(withdrawal.id, %[1]s.id) IN ('short', 'unclear'))))`

func promoteLateEvents(tx *gorm.DB, transaction *models.ChainTransaction, now time.Time) error {
	result := tx.Model(&models.ChainEvent{}).
		Where("chain_transaction_id = ? AND block_position = ? AND block_hash = ? AND status = 'observed'",
			transaction.ID, transaction.InclusionPosition, transaction.InclusionBlockHash).
		Updates(map[string]any{
			"status": models.ChainEventStatusCanonical, "finality": models.ChainFinalityConfirmed, "updated_at": now,
		})
	if result.Error != nil {
		return fmt.Errorf("promote late chain events: %w", result.Error)
	}
	return nil
}

// Once a transaction is claimed, any failure is its own, a refusal at COMMIT included, so the drain parks it.
func decisionError(claimed uuid.UUID, err error) error {
	if err == nil || claimed == uuid.Nil {
		return err
	}
	return &TransactionError{TransactionID: claimed, Err: err}
}

// One statement per predicate so idx_chain_transactions_state bounds each; an OR would scan the whole chain.
type claim struct {
	sql  string
	args []any
}

// The skipped ids are bound last, after the arm's own arguments.
const claimSelect = `
	SELECT * FROM chain_transactions
	 WHERE blockchain_id = ? AND (%s)
	   AND NOT (id = ANY(?::uuid[]))
	 ORDER BY created_at, id
	 LIMIT 1
	 FOR UPDATE SKIP LOCKED`

func cursorClaims(blockchainID uuid.UUID, checkpoint checkpointSnapshot, continuousPosition int64) []claim {
	return []claim{
		{
			sql: fmt.Sprintf(claimSelect, `
				state IN ('detected', 'confirming') AND (
					processed_position IS DISTINCT FROM ? OR
					scanner_stale IS DISTINCT FROM ? OR
					scanner_lag IS DISTINCT FROM ? OR
					confirmation_calculated_at < ?
				)`),
			args: []any{blockchainID, continuousPosition, checkpoint.ScannerStale, checkpoint.ScannerLag, checkpoint.NodeHeadsObservedAt},
		},
		{
			sql: fmt.Sprintf(claimSelect, `
				state = 'reverted' AND EXISTS (
					SELECT 1
					FROM project_asset_postings posting
					JOIN chain_effects effect ON effect.id = posting.chain_effect_id
					JOIN chain_events event ON event.id = effect.event_id
					WHERE event.chain_transaction_id = chain_transactions.id
					  AND NOT EXISTS (
						SELECT 1 FROM project_asset_postings reversal
						WHERE reversal.reverses_posting_id = posting.id
					  )
				)`),
			args: []any{blockchainID},
		},
	}
}

// Links can arrive after confirmation, and nothing else revisits a confirmed transaction.
// O(history) per caught-up cycle; if that costs too much, use a trigger-invalidated watermark, never a time bound.
func lateLinkClaim(blockchainID uuid.UUID) claim {
	return claim{
		sql: fmt.Sprintf(claimSelect, fmt.Sprintf(`
			state = 'confirmed' AND id IN (
				SELECT owned.chain_transaction_id
				  FROM (%s) AS owned
				 WHERE NOT EXISTS (
					SELECT 1 FROM project_asset_postings posting
					WHERE posting.chain_effect_id = owned.effect_id
				 )
			)`, ownedConfirmedEffectsQuery("event.blockchain_id = ?"))),
		args: []any{blockchainID, blockchainID, blockchainID, blockchainID},
	}
}

// GORM expands an empty slice to (NULL), which filters out every row, so render a uuid[] literal.
func skipArray(skip []uuid.UUID) string {
	ids := make([]string, 0, len(skip))
	for _, id := range skip {
		ids = append(ids, id.String())
	}
	return "{" + strings.Join(ids, ",") + "}"
}

func claimTransaction(tx *gorm.DB, skip []uuid.UUID, claims ...claim) (models.ChainTransaction, error) {
	skipped := skipArray(skip)
	for _, candidate := range claims {
		var transaction models.ChainTransaction
		result := tx.Raw(candidate.sql, append(candidate.args, skipped)...).Scan(&transaction)
		if result.Error != nil {
			return models.ChainTransaction{}, fmt.Errorf("claim chain transaction confirmation: %w", result.Error)
		}
		if result.RowsAffected == 1 {
			return transaction, nil
		}
	}
	return models.ChainTransaction{}, ErrNoTransaction
}

type checkpointSnapshot struct {
	NextPosition        int64      `gorm:"column:next_position"`
	SafePosition        *int64     `gorm:"column:safe_position"`
	FinalizedPosition   *int64     `gorm:"column:finalized_position"`
	NodeHeadsObservedAt time.Time  `gorm:"column:node_heads_observed_at"`
	ScannerStale        bool       `gorm:"column:scanner_stale"`
	ScannerLag          *int64     `gorm:"column:scanner_lag"`
	HaltedAt            *time.Time `gorm:"column:halted_at"`
}

// KEY SHARE blocks the scanner's FOR UPDATE reorg fence and rewind but not its NO KEY UPDATE claim and block commits;
// a stronger lock would read, under the claim's SKIP LOCKED, as another replica's lease and drain nothing.
func loadCheckpoint(tx *gorm.DB, blockchainID uuid.UUID, stream string) (checkpointSnapshot, error) {
	var checkpoint checkpointSnapshot
	result := tx.Raw(`
		SELECT next_position, safe_position, finalized_position,
		       node_heads_observed_at, scanner_stale, scanner_lag, halted_at
		FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?
		FOR KEY SHARE
	`, blockchainID, stream).Scan(&checkpoint)
	if result.Error != nil {
		return checkpointSnapshot{}, fmt.Errorf("load confirmation checkpoint: %w", result.Error)
	}
	if result.RowsAffected != 1 || checkpoint.NodeHeadsObservedAt.IsZero() {
		return checkpointSnapshot{}, errors.New("confirmation checkpoint is unavailable or has no verified heads")
	}
	if checkpoint.HaltedAt != nil {
		return checkpointSnapshot{}, errors.New("confirmation checkpoint is halted")
	}
	return checkpoint, nil
}

func (c checkpointSnapshot) continuousPosition() (int64, error) {
	if c.NextPosition <= 0 {
		return 0, errors.New("confirmation checkpoint has no continuously processed position")
	}
	return c.NextPosition - 1, nil
}

func (p *Processor) advanceTx(
	ctx context.Context,
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	checkpoint checkpointSnapshot,
	continuousPosition int64,
	now time.Time,
) error {
	if transaction.InclusionPosition == nil || *transaction.InclusionPosition < 0 {
		return errors.New("included chain transaction has no valid inclusion position")
	}
	updates, confirmed, finality, err := confirmationUpdates(transaction, checkpoint, continuousPosition, now)
	if err != nil {
		return err
	}
	if confirmed {
		result := tx.Model(&models.ChainEvent{}).
			Where("chain_transaction_id = ? AND block_position = ? AND block_hash = ? AND status <> 'orphaned'",
				transaction.ID, transaction.InclusionPosition, transaction.InclusionBlockHash).
			Updates(map[string]any{
				"status": models.ChainEventStatusCanonical, "finality": finality, "updated_at": now,
			})
		if result.Error != nil {
			return fmt.Errorf("promote confirmed chain events: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return errors.New("confirmed transaction has no matching non-orphaned canonical events")
		}
	}
	result := tx.Model(&models.ChainTransaction{}).Where("id = ? AND state IN ('detected', 'confirming')", transaction.ID).Updates(updates)
	if result.Error != nil {
		return fmt.Errorf("advance chain transaction confirmation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("chain transaction confirmation state changed concurrently")
	}
	if !confirmed {
		return nil
	}
	// First: a payout that took its re-inclusion's other outcome is announced as what it now is.
	if err := p.resolveOutboundCanonicalReorg(ctx, tx, transaction, now); err != nil {
		return err
	}
	if err := linkOwnOutbound(tx, transaction, p.workerID, now); err != nil {
		return err
	}
	if err := p.materializeConfirmedEffects(ctx, tx, transaction, now); err != nil {
		return err
	}
	return p.resolveSweepCanonicalReorg(ctx, tx, transaction, now)
}

func confirmationUpdates(
	transaction *models.ChainTransaction,
	checkpoint checkpointSnapshot,
	continuousPosition int64,
	now time.Time,
) (map[string]any, bool, models.ChainFinality, error) {
	lag := cloneInt64(checkpoint.ScannerLag)
	base := map[string]any{
		"processed_position":         continuousPosition,
		"confirmation_calculated_at": now,
		"scanner_stale":              checkpoint.ScannerStale,
		"scanner_lag":                lag,
		"updated_at":                 now,
	}
	switch transaction.ConfirmationMode {
	case models.ConfirmationPolicyModeCount:
		if transaction.RequiredConfirmationCount == nil || *transaction.RequiredConfirmationCount <= 0 {
			return nil, false, "", errors.New("count transaction has no positive policy snapshot")
		}
		inclusion := uint64(*transaction.InclusionPosition)
		processed := uint64(continuousPosition)
		model, err := confirmations.CalculateCount(confirmations.CountInput{
			InclusionPosition: &inclusion,
			ProcessedPosition: &processed,
			Required:          uint64(*transaction.RequiredConfirmationCount),
			Metadata: confirmations.Metadata{
				PolicyID: transaction.EffectivePolicyID.String(), PolicyVersion: uint64(transaction.EffectivePolicyVersion),
				CalculatedAt: now, ScannerStale: checkpoint.ScannerStale, ScannerLag: int64ToUint64(lag),
			},
		})
		if err != nil {
			return nil, false, "", fmt.Errorf("calculate count confirmations: %w", err)
		}
		state := modelState(model.State)
		base["state"] = state
		base["current_confirmation_count"] = uint64PointerToInt64(model.Current)
		base["remaining_confirmation_count"] = uint64PointerToInt64(model.Remaining)
		base["progress_percent"] = uint8PointerToInt16(model.ProgressPercent)
		base["required_position"] = uint64PointerToInt64(model.RequiredPosition)
		confirmed := state == models.ChainTransactionStateConfirmed
		if confirmed {
			base["confirmed_at"] = now
		}
		return base, confirmed, models.ChainFinalityConfirmed, nil
	case models.ConfirmationPolicyModeSafeTag, models.ConfirmationPolicyModeFinalizedTag:
		phase := evmPhase(*transaction.InclusionPosition, continuousPosition, checkpoint.SafePosition, checkpoint.FinalizedPosition)
		if transaction.TargetPhase == nil {
			return nil, false, "", errors.New("phase transaction has no target policy snapshot")
		}
		mode := confirmations.Mode(transaction.ConfirmationMode)
		model, err := confirmations.CalculatePhase(confirmations.PhaseInput{
			Mode: mode, CurrentPhase: confirmations.Phase(phase), TargetPhase: confirmations.Phase(*transaction.TargetPhase),
			Metadata: confirmations.Metadata{
				PolicyID: transaction.EffectivePolicyID.String(), PolicyVersion: uint64(transaction.EffectivePolicyVersion),
				CalculatedAt: now, ScannerStale: checkpoint.ScannerStale, ScannerLag: int64ToUint64(lag),
			},
		})
		if err != nil {
			return nil, false, "", fmt.Errorf("calculate phase confirmations: %w", err)
		}
		state := modelState(model.State)
		base["state"] = state
		base["current_phase"] = phase
		confirmed := state == models.ChainTransactionStateConfirmed
		if confirmed {
			base["confirmed_at"] = now
		}
		finality := models.ChainFinalityConfirmed
		if phase == models.ConfirmationPhaseFinalized {
			finality = models.ChainFinalityFinalized
		}
		return base, confirmed, finality, nil
	default:
		return nil, false, "", fmt.Errorf("confirmation worker does not own mode %q", transaction.ConfirmationMode)
	}
}

func evmPhase(inclusion, processed int64, safe, finalized *int64) models.ConfirmationPhase {
	switch {
	case finalized != nil && *finalized >= inclusion:
		return models.ConfirmationPhaseFinalized
	case safe != nil && *safe >= inclusion:
		return models.ConfirmationPhaseSafe
	case processed >= inclusion:
		return models.ConfirmationPhaseIncluded
	default:
		return models.ConfirmationPhasePending
	}
}

func modelState(state confirmations.State) models.ChainTransactionState {
	return models.ChainTransactionState(state)
}

type confirmedEffectRow struct {
	EffectID     uuid.UUID              `gorm:"column:effect_id"`
	BlockchainID uuid.UUID              `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID              `gorm:"column:chain_asset_id"`
	Amount       string                 `gorm:"column:amount"`
	Kind         models.ChainEffectKind `gorm:"column:kind"`
	EffectiveAt  time.Time              `gorm:"column:effective_at"`
	EffectIndex  int                    `gorm:"column:effect_index"`
}

func ownedTransactionAmounts(
	tx *gorm.DB, transactionID uuid.UUID,
) ([]map[string]string, error) {
	var rows []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       string    `gorm:"column:amount"`
	}
	// The UNION names the transaction once per branch, and the payout arm once more.
	inner := ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")
	arguments := make([]any, 0, strings.Count(inner, "?")+1)
	for range strings.Count(inner, "?") + 1 {
		arguments = append(arguments, transactionID)
	}
	// The payout arm is getTransaction's: by the schema's outcome, one that failed or moved nothing paid no principal.
	query := fmt.Sprintf(`
		SELECT movement.chain_asset_id, SUM(movement.amount)::text AS amount
		  FROM (
		       SELECT owned.chain_asset_id, owned.amount::numeric AS amount
		         FROM (%s) AS owned
		        WHERE owned.kind <> 'fee'
		       UNION ALL
		       SELECT withdrawal.chain_asset_id, -withdrawal.amount
		         FROM withdrawals AS withdrawal
		         JOIN chain_transactions AS chain_tx
		           ON chain_tx.id = withdrawal.chain_transaction_id
		          AND chain_tx.blockchain_id = withdrawal.blockchain_id
		        WHERE withdrawal.chain_transaction_id = ?
		          AND withdrawal.status <> 'failed'
		          AND chain_tx.state <> 'reverted'
		          AND COALESCE(public.withdrawal_transaction_outcome(withdrawal.id, chain_tx.id), chain_tx.succeeded)
		              IS NOT FALSE
		       ) AS movement
		 GROUP BY movement.chain_asset_id
		 ORDER BY movement.chain_asset_id
	`, inner)
	if err := tx.Raw(query, arguments...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load owned transaction amounts: %w", err)
	}
	amounts := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		// Written as REST writes it: no trailing zeros.
		amount, err := ledger.ParseExactAmount(row.Amount)
		if err != nil {
			return nil, fmt.Errorf("load owned transaction amounts: %w", err)
		}
		amounts = append(amounts, map[string]string{
			"asset_id": row.ChainAssetID.String(),
			"amount":   amount.String(),
		})
	}
	return amounts, nil
}

// Materialisation and the late-link claim must share this text, or the claim loops or misses effects.
// The UNION branches must stay disjoint: a duplicate row is a duplicate posting.
func ownedConfirmedEffectsQuery(scope string) string {
	return fmt.Sprintf(`
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at,
		       effect.effect_index, event.chain_transaction_id
		FROM chain_effects effect
		JOIN chain_events event
		  ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		JOIN deposit_wallets deposit
		  ON deposit.wallet_id = effect.wallet_id
		 AND deposit.blockchain_id = effect.blockchain_id
		 AND deposit.status = 'active'
		JOIN project_chain_transactions visibility
		  ON visibility.chain_transaction_id = event.chain_transaction_id
		 AND visibility.blockchain_id = event.blockchain_id
		WHERE %[1]s
		  AND event.status = 'canonical'
		  AND event.finality IN ('confirmed', 'finalized')
		  AND effect.wallet_id IS NOT NULL
		UNION ALL
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at,
		       effect.effect_index, event.chain_transaction_id
		FROM chain_effects effect
		JOIN chain_events event
		  ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		JOIN evm_sweep_transaction_links link
		  ON link.chain_transaction_id = event.chain_transaction_id
		 AND link.blockchain_id = event.blockchain_id
		JOIN project_chain_transactions visibility
		  ON visibility.chain_transaction_id = event.chain_transaction_id
		 AND visibility.blockchain_id = event.blockchain_id
		WHERE %[1]s
		  AND event.status = 'canonical'
		  AND event.finality IN ('confirmed', 'finalized')
		  AND effect.wallet_id IS NULL
		  -- No lower(): case folding is the ingest layer's decision, not
		  -- this predicate's. An EVM network ingests with
		  -- AddressCaseInsensitive so these are already lowercase, and the
		  -- link columns are CHECK-pinned lowercase hex — so dropping it
		  -- changes nothing for EVM. A chain ingesting with AddressExact
		  -- (Tron base58check, which is case-sensitive and starts 'T')
		  -- could never match a folded address, and the treasury credit
		  -- would be silently dropped, leaving the project ledger short by
		  -- the sweep's own principal.
		  AND btrim(effect.address) IN (
		      link.source_address, link.destination_address
		  )
		UNION ALL
		-- The same counterparty problem, on the chain where it takes a
		-- different shape. A Bitcoin consolidation spends MANY deposit
		-- addresses into ONE treasury address, so its link set is one row per
		-- address rather than a single source/destination pair, and the
		-- treasury is the row that matters: without it the deposit legs post
		-- their debits and nothing posts the credit, so a sweep silently
		-- removes its entire principal from the project's ledger.
		--
		-- Restricted to the treasury row on purpose. The source addresses are
		-- deposit wallets and are already claimed by the first branch; letting
		-- this branch match them too would post each debit twice.
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at,
		       effect.effect_index, event.chain_transaction_id
		FROM chain_effects effect
		JOIN chain_events event
		  ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		JOIN bitcoin_sweep_transaction_links bitcoin_link
		  ON bitcoin_link.chain_transaction_id = event.chain_transaction_id
		 AND bitcoin_link.blockchain_id = effect.blockchain_id
		 AND bitcoin_link.is_treasury
		JOIN project_chain_transactions visibility
		  ON visibility.chain_transaction_id = event.chain_transaction_id
		 AND visibility.blockchain_id = event.blockchain_id
		WHERE %[1]s
		  AND event.status = 'canonical'
		  AND event.finality IN ('confirmed', 'finalized')
		  AND effect.wallet_id IS NULL
		  -- No lower(), for the reason given above and more sharply here:
		  -- Bitcoin addresses are bech32 or base58check, both case
		  -- significant, and neither survives folding.
		  AND btrim(effect.address) = bitcoin_link.address
	`, scope)
}

func (p *Processor) materializeConfirmedEffects(ctx context.Context, tx *gorm.DB, transaction *models.ChainTransaction, now time.Time) error {
	var effects []confirmedEffectRow
	if err := tx.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT effect_id, blockchain_id, chain_asset_id,
		       amount, kind, effective_at, effect_index
		  FROM (%s) AS owned
		 ORDER BY effect_index, effect_id
	`, ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")), transaction.ID, transaction.ID, transaction.ID).Scan(&effects).Error; err != nil {
		return fmt.Errorf("load confirmed controlled effects: %w", err)
	}
	treasury, err := treasuryMayPost(tx, transaction.ID)
	if err != nil {
		return err
	}
	if treasury {
		// A Count holds it exclusively, so the pin read here is the newest one.
		if err := treasurycustody.LockShared(tx, transaction.BlockchainID); err != nil {
			return err
		}
		outside, err := treasuryEffects(tx, transaction.ID)
		if err != nil {
			return err
		}
		effects = append(effects, outside...)
	}
	reapplicationAudits := make(map[uuid.UUID]uuid.UUID)
	for _, effect := range effects {
		root, leaf, err := p.postEffect(tx, effect, now)
		if err != nil {
			return err
		}
		if leaf.Direction == root.Direction {
			continue
		}
		auditID, ok := reapplicationAudits[transaction.ID]
		if !ok {
			auditID, err = appendChainEffectCycleAudit(
				tx, p.workerID, transaction.ID, transaction.TxHash,
				transaction.InclusionBlockHash, "ledger.chain_effects.reapplied",
				"canonical_chain_reinclusion", now,
			)
			if err != nil {
				return err
			}
			reapplicationAudits[transaction.ID] = auditID
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("reapply confirmed chain effect: %w", err)
		}
	}
	if treasury {
		if err := raiseTreasuryIncidents(tx, transaction.ID); err != nil {
			return err
		}
	}
	if err := raiseFailedPayoutLanded(tx, transaction.ID); err != nil {
		return err
	}
	if err := followUnrequestedArrivals(tx, transaction.ID); err != nil {
		return err
	}
	// Announces the confirmation unless a payout holds it, or repeats it when a late link or late event changed it.
	return p.appendStatusOutbox(
		tx, transaction, "transaction.confirmed", models.ChainTransactionStateConfirmed, now)
}

// An effect posts at most once (uq_project_asset_postings_effect); returns its posting chain's root and leaf.
func (p *Processor) postEffect(
	tx *gorm.DB, effect confirmedEffectRow, now time.Time,
) (models.ProjectAssetPosting, models.ProjectAssetPosting, error) {
	var none models.ProjectAssetPosting
	account, err := ensureProjectAccount(tx, effect, now)
	if err != nil {
		return none, none, err
	}
	amount := strings.TrimPrefix(effect.Amount, "-")
	direction := models.ProjectAssetPostingDirectionCredit
	if strings.HasPrefix(effect.Amount, "-") {
		direction = models.ProjectAssetPostingDirectionDebit
	}
	role := models.ProjectAssetPostingRoleChainEffect
	if effect.Kind == models.ChainEffectKindFee {
		role = models.ProjectAssetPostingRoleNetworkFee
	}
	exactAmount, err := ledger.ParseExactAmount(amount)
	if err != nil {
		return none, none, fmt.Errorf("load confirmed effect posting amount: %w", err)
	}
	if exactAmount.IsZero() {
		return none, none, errors.New("confirmed chain effect has a zero posting amount")
	}
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: effect.BlockchainID, ChainAssetID: effect.ChainAssetID,
		Direction: direction, Amount: exactAmount, RawAmount: amount,
		Role: role, SourceType: models.ProjectAssetPostingSourceChainEffect,
		ChainEffectID: &effect.EffectID, CreatedBy: p.workerID,
		EffectiveAt: effect.EffectiveAt.UTC(), CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&posting).Error; err != nil {
		return none, none, fmt.Errorf("insert confirmed effect posting: %w", err)
	}

	var root models.ProjectAssetPosting
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain_effect_id = ?", effect.EffectID).First(&root).Error; err != nil {
		return none, none, fmt.Errorf("lock confirmed effect posting root: %w", err)
	}
	if err := validateChainEffectPostingRoot(root, account, effect, direction, role, exactAmount); err != nil {
		return none, none, err
	}
	leaf, err := lockPostingChainLeaf(tx, root)
	if err != nil {
		return none, none, err
	}
	return root, leaf, nil
}

func ensureProjectAccount(tx *gorm.DB, effect confirmedEffectRow, now time.Time) (models.ProjectAssetAccount, error) {
	record := models.ProjectAssetAccount{
		ID: uuid.New(), BlockchainID: effect.BlockchainID,
		ChainAssetID: effect.ChainAssetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return models.ProjectAssetAccount{}, fmt.Errorf("ensure project asset account: %w", err)
	}
	var account models.ProjectAssetAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain_asset_id = ?", effect.ChainAssetID).
		First(&account).Error; err != nil {
		return models.ProjectAssetAccount{}, fmt.Errorf("load project asset account: %w", err)
	}
	if account.BlockchainID != effect.BlockchainID || account.Status == models.ProjectAssetAccountStatusClosed {
		return models.ProjectAssetAccount{}, errors.New("project asset account is closed or belongs to another network")
	}
	return account, nil
}

// Runs inside the scanner's own rollback transaction.
func (p *Processor) ReverseReorgTx(ctx context.Context, tx *gorm.DB, transactionID uuid.UUID, now time.Time) error {
	if p == nil || tx == nil || transactionID == uuid.Nil {
		return errors.New("invalid reorg reversal request")
	}
	if err := p.projectOutboundCanonicalReorg(ctx, tx, transactionID, now); err != nil {
		return err
	}
	if err := p.projectSweepCanonicalReorg(ctx, tx, transactionID, now); err != nil {
		return err
	}
	type originalPosting struct {
		models.ProjectAssetPosting
		TxHash string `gorm:"column:tx_hash"`
	}
	var originals []originalPosting
	if err := tx.WithContext(ctx).Raw(`
		SELECT posting.*, transaction.tx_hash
		FROM project_asset_postings posting
		JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		JOIN chain_events event ON event.id = effect.event_id
		JOIN chain_transactions transaction ON transaction.id = event.chain_transaction_id
		WHERE transaction.id = ? AND transaction.state = 'reverted'
		  AND posting.source_type = 'chain_effect'
		ORDER BY posting.id
		FOR UPDATE OF posting
	`, transactionID).Scan(&originals).Error; err != nil {
		return fmt.Errorf("load reorg postings: %w", err)
	}
	audits := make(map[uuid.UUID]uuid.UUID)
	for _, original := range originals {
		leaf, err := lockPostingChainLeaf(tx, original.ProjectAssetPosting)
		if err != nil {
			return err
		}
		if leaf.Direction != original.Direction {
			continue
		}
		auditID, ok := audits[transactionID]
		if !ok {
			auditID, err = appendChainEffectCycleAudit(
				tx, p.workerID, transactionID, original.TxHash, nil,
				"ledger.chain_effects.reversed", "canonical_chain_reorg", now,
			)
			if err != nil {
				return err
			}
			audits[transactionID] = auditID
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("insert reorg reversal posting: %w", err)
		}
	}
	if err := followUnrequestedArrivals(tx, transactionID); err != nil {
		return err
	}
	var transaction models.ChainTransaction
	if err := tx.First(&transaction, "id = ?", transactionID).Error; err != nil {
		return fmt.Errorf("load reverted transaction for outbox: %w", err)
	}
	return p.appendStatusOutbox(tx, &transaction, "transaction.reverted", models.ChainTransactionStateReverted, now)
}

func (p *Processor) appendStatusOutbox(
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	eventType string,
	status models.ChainTransactionState,
	now time.Time,
) error {
	// A visibility row makes a transaction the install's own; the treasury's movements have none.
	var visible bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM project_chain_transactions
			 WHERE chain_transaction_id = landed.id
		) AND (? <> 'confirmed' OR NOT `+fmt.Sprintf(payoutHold, "landed")+`)
		  FROM chain_transactions AS landed
		 WHERE landed.id = ?
	`, string(status), transaction.ID).Scan(&visible).Error; err != nil {
		return fmt.Errorf("load transaction visibility for outbox: %w", err)
	}
	if !visible {
		return nil
	}
	scope, payloadCoordinate, err := statusOutboxScope(tx, transaction, status)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"transaction_id": transaction.ID.String(), "network_id": transaction.BlockchainID.String(),
		"tx_hash": transaction.TxHash, "status": string(status),
	}
	for key, value := range payloadCoordinate {
		payload[key] = value
	}
	wallets, moved, err := statusOutboxStatement(tx, transaction.ID, status)
	if err != nil {
		return err
	}
	if moved != nil {
		payload["amounts"] = moved
	}
	if wallets != nil {
		payload["wallets"] = wallets
	}
	key := "chain-transaction:" + transaction.ID.String() + ":" + string(status) + ":" + scope
	if status == models.ChainTransactionStateConfirmed {
		repeat, announce, err := confirmationRepeat(tx, key, transaction.ID, payload["canonicality_generation"], wallets, moved)
		if err != nil || !announce {
			return err
		}
		key += repeat
	}
	payloadBytes, _ := json.Marshal(payload)
	record := models.OutboxEvent{
		ID: uuid.New(), DeduplicationKey: key,
		EventType: eventType, AggregateType: "chain_transaction", AggregateID: transaction.ID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payloadBytes), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return fmt.Errorf("append transaction status outbox: %w", err)
	}
	return nil
}

type statusOutboxWallet struct {
	WalletID   string              `json:"wallet_id"`
	ExternalID string              `json:"external_id"`
	Amounts    []map[string]string `json:"amounts"`
}

// A late change of its customers or amounts repeats the generation's confirmation; a statement already sent is not.
// The generation's first confirmation takes key itself, the key latePayoutClaim reads.
func confirmationRepeat(
	tx *gorm.DB, key string, transactionID uuid.UUID, generation any, wallets, amounts json.RawMessage,
) (string, bool, error) {
	var named, moved *string
	if wallets != nil {
		named = new(string(wallets))
	}
	if amounts != nil {
		moved = new(string(amounts))
	}
	var announced struct {
		Taken bool `gorm:"column:taken"`
		Same  bool `gorm:"column:same"`
	}
	// As text: an older writer spelled the generation as a JSON string.
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM outbox_events WHERE deduplication_key = ?) AS taken,
		       COALESCE(bool_or(payload->'wallets' IS NOT DISTINCT FROM ?::jsonb
		                    AND payload->'amounts' IS NOT DISTINCT FROM ?::jsonb), false) AS same
		  FROM outbox_events
		 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? AND event_type = 'transaction.confirmed'
		   AND payload->>'canonicality_generation' = ?::bigint::text
	`, key, named, moved, transactionID.String(), generation).Scan(&announced).Error; err != nil {
		return "", false, fmt.Errorf("load the generation's confirmations: %w", err)
	}
	if !announced.Taken {
		return "", true, nil
	}
	if announced.Same {
		return "", false, nil
	}
	stated, _ := json.Marshal([]json.RawMessage{wallets, amounts})
	digest := sha256.Sum256(stated)
	return ":" + hex.EncodeToString(digest[:]), true, nil
}

// Customer payments: the ledger's deposit-wallet branch, fee excluded, positive, not sqlfrag.SentByOwnWallet.
// A revert restates what its generation's confirmations stated: each customer named, the newest amounts.
func statusOutboxStatement(
	tx *gorm.DB, transactionID uuid.UUID, status models.ChainTransactionState,
) (json.RawMessage, json.RawMessage, error) {
	if status == models.ChainTransactionStateReverted {
		var stated []struct {
			Wallets string  `gorm:"column:wallets"`
			Amounts *string `gorm:"column:amounts"`
		}
		if err := tx.Raw(`
			SELECT COALESCE(confirmed.payload->'wallets', '[]')::text AS wallets,
			       (confirmed.payload->'amounts')::text AS amounts
			  FROM outbox_events AS confirmed
			 WHERE confirmed.aggregate_type = 'chain_transaction'
			   AND confirmed.aggregate_id = ?
			   AND confirmed.event_type = 'transaction.confirmed'
			   AND confirmed.payload->>'canonicality_generation' = (
			       SELECT (canonicality_generation - 1)::text FROM chain_transactions WHERE id = ?)
			 ORDER BY confirmed.occurred_at, confirmed.id
		`, transactionID.String(), transactionID).Scan(&stated).Error; err != nil {
			return nil, nil, fmt.Errorf("load the reverted confirmations: %w", err)
		}
		var lists []string
		var newest *string
		for _, confirmation := range stated {
			lists, newest = append(lists, confirmation.Wallets), confirmation.Amounts
		}
		wallets, err := walletUnion(lists)
		if err != nil || newest == nil {
			return wallets, nil, err
		}
		return wallets, json.RawMessage(*newest), nil
	}
	amounts, err := ownedTransactionAmounts(tx, transactionID)
	if err != nil {
		return nil, nil, err
	}
	var moved json.RawMessage
	if len(amounts) > 0 {
		moved, _ = json.Marshal(amounts)
	}
	var rows []struct {
		WalletID     uuid.UUID `gorm:"column:wallet_id"`
		ExternalID   string    `gorm:"column:external_id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       string    `gorm:"column:amount"`
	}
	inner := ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")
	arguments := make([]any, strings.Count(inner, "?"))
	for index := range arguments {
		arguments[index] = transactionID
	}
	// Only the deposit-wallet branch owns an effect that names a wallet.
	if err := tx.Raw(fmt.Sprintf(`
		SELECT deposit.id AS wallet_id, deposit.external_id, owned.chain_asset_id,
		       SUM(owned.amount::numeric)::text AS amount
		  FROM (%s) AS owned
		  JOIN chain_effects AS effect ON effect.id = owned.effect_id
		  JOIN deposit_wallets AS deposit
		    ON deposit.wallet_id = effect.wallet_id AND deposit.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS payment ON payment.id = owned.chain_transaction_id
		 WHERE owned.kind <> 'fee' AND NOT %s
		 GROUP BY deposit.id, deposit.external_id, owned.chain_asset_id
		HAVING SUM(owned.amount::numeric) > 0
		 ORDER BY deposit.id, owned.chain_asset_id
	`, inner, sqlfrag.SentByOwnWallet("payment", "owned.chain_asset_id")), arguments...).Scan(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("load the transaction's customer addresses: %w", err)
	}
	var wallets []statusOutboxWallet
	for _, row := range rows {
		amount, err := ledger.ParseExactAmount(row.Amount)
		if err != nil {
			return nil, nil, fmt.Errorf("load the transaction's customer addresses: %w", err)
		}
		if last := len(wallets) - 1; last < 0 || wallets[last].WalletID != row.WalletID.String() {
			wallets = append(wallets, statusOutboxWallet{WalletID: row.WalletID.String(), ExternalID: row.ExternalID})
		}
		wallet := &wallets[len(wallets)-1]
		wallet.Amounts = append(wallet.Amounts, map[string]string{
			"asset_id": row.ChainAssetID.String(), "amount": amount.String(),
		})
	}
	if len(wallets) == 0 {
		return nil, moved, nil
	}
	named, err := json.Marshal(wallets)
	return named, moved, err
}

// Every customer and asset the lists name, each with its amount in the newest list naming it; lists come oldest first.
func walletUnion(lists []string) (json.RawMessage, error) {
	type credit struct{ wallet, asset string }
	amounts := map[credit]string{}
	references := map[string]string{}
	for _, list := range lists {
		var wallets []statusOutboxWallet
		if err := json.Unmarshal([]byte(list), &wallets); err != nil {
			return nil, fmt.Errorf("decode a confirmation's wallets: %w", err)
		}
		for _, wallet := range wallets {
			references[wallet.WalletID] = wallet.ExternalID
			for _, amount := range wallet.Amounts {
				amounts[credit{wallet.WalletID, amount["asset_id"]}] = amount["amount"]
			}
		}
	}
	if len(amounts) == 0 {
		return nil, nil
	}
	var union []statusOutboxWallet
	for _, key := range slices.SortedFunc(maps.Keys(amounts), func(a, b credit) int {
		return cmp.Or(strings.Compare(a.wallet, b.wallet), strings.Compare(a.asset, b.asset))
	}) {
		if last := len(union) - 1; last < 0 || union[last].WalletID != key.wallet {
			union = append(union, statusOutboxWallet{WalletID: key.wallet, ExternalID: references[key.wallet]})
		}
		wallet := &union[len(union)-1]
		wallet.Amounts = append(wallet.Amounts, map[string]string{"asset_id": key.asset, "amount": amounts[key]})
	}
	return json.Marshal(union)
}

func statusOutboxScope(
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	status models.ChainTransactionState,
) (string, map[string]any, error) {
	if tx == nil || transaction == nil || transaction.ID == uuid.Nil {
		return "", nil, errors.New("invalid transaction status outbox scope")
	}
	canonicalityGeneration, err := loadCanonicalityGeneration(tx, transaction.ID, transaction.BlockchainID)
	if err != nil {
		return "", nil, err
	}
	if status == models.ChainTransactionStateConfirmed {
		if transaction.InclusionBlockHash == nil || strings.TrimSpace(*transaction.InclusionBlockHash) == "" {
			return "", nil, errors.New("confirmed transaction status event has no inclusion block hash")
		}
		scope := fmt.Sprintf("%s:canonicality-generation:%d", *transaction.InclusionBlockHash, canonicalityGeneration)
		payload := map[string]any{
			"inclusion_block_hash":    *transaction.InclusionBlockHash,
			"canonicality_generation": canonicalityGeneration,
		}
		generation, found, err := latestOutboundReorgGeneration(tx, transaction.ID, false)
		if err != nil {
			return "", nil, err
		}
		if found {
			payload["reorg_generation"] = generation
		}
		return scope, payload, nil
	}
	if status != models.ChainTransactionStateReverted {
		return string(status), nil, nil
	}

	var coordinate struct {
		BlockHash string `gorm:"column:block_hash"`
	}
	result := tx.Raw(`
		SELECT event.block_hash
		  FROM chain_events event
		 WHERE event.chain_transaction_id = ?
		   AND event.block_hash IS NOT NULL
		 ORDER BY CASE event.status WHEN 'canonical' THEN 0 ELSE 1 END,
		          event.block_position DESC, event.updated_at DESC, event.id
		 LIMIT 1
	`, transaction.ID).Scan(&coordinate)
	if result.Error != nil {
		return "", nil, fmt.Errorf("load reverted transaction former inclusion: %w", result.Error)
	}
	if result.RowsAffected != 1 || strings.TrimSpace(coordinate.BlockHash) == "" {
		return "", nil, errors.New("reverted transaction status event has no canonical former inclusion")
	}
	scope := fmt.Sprintf("%s:canonicality-generation:%d", coordinate.BlockHash, canonicalityGeneration)
	payload := map[string]any{
		"former_inclusion_block_hash": coordinate.BlockHash,
		"canonicality_generation":     canonicalityGeneration,
	}
	generation, found, err := latestOutboundReorgGeneration(tx, transaction.ID, true)
	if err != nil {
		return "", nil, err
	}
	if found {
		payload["reorg_generation"] = generation
	}
	return scope, payload, nil
}

func loadCanonicalityGeneration(tx *gorm.DB, transactionID, blockchainID uuid.UUID) (int64, error) {
	var row struct {
		Generation int64 `gorm:"column:canonicality_generation"`
	}
	result := tx.Table("chain_transactions").
		Select("canonicality_generation").
		Where("id = ? AND blockchain_id = ?", transactionID, blockchainID).
		Limit(1).Scan(&row)
	if result.Error != nil {
		return 0, fmt.Errorf("load chain transaction canonicality generation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.Generation <= 0 {
		return 0, errors.New("chain transaction canonicality generation is unavailable")
	}
	return row.Generation, nil
}

// Cycles can reuse a block hash: a reverted event belongs to the unresolved case, a confirmed one to the latest.
func latestOutboundReorgGeneration(tx *gorm.DB, transactionID uuid.UUID, unresolvedOnly bool) (int64, bool, error) {
	var row struct {
		Generation int64 `gorm:"column:generation"`
	}
	query := tx.Table("outbound_canonical_reorg_cases").
		Select("generation").
		Where("chain_transaction_id = ?", transactionID)
	if unresolvedOnly {
		query = query.Where("status <> 'resolved'")
	}
	result := query.Order("generation DESC").Limit(1).Scan(&row)
	if result.Error != nil {
		return 0, false, fmt.Errorf("load outbound canonical reorg event generation: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return 0, false, nil
	}
	if row.Generation <= 0 {
		return 0, false, errors.New("outbound canonical reorg event has invalid generation")
	}
	return row.Generation, true, nil
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func int64ToUint64(value *int64) *uint64 {
	if value == nil || *value < 0 {
		return nil
	}
	copy := uint64(*value)
	return &copy
}

func uint64PointerToInt64(value *uint64) *int64 {
	if value == nil {
		return nil
	}
	copy := int64(*value)
	return &copy
}

func uint8PointerToInt16(value *uint8) *int16 {
	if value == nil {
		return nil
	}
	copy := int16(*value)
	return &copy
}
