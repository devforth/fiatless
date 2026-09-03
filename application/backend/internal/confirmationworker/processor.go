// Package confirmationworker advances persisted confirmation snapshots only
// from continuously processed scanner checkpoints. It also materializes and
// reverses exact project postings at the confirmation/reorg boundary.
package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/confirmations"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrNoTransaction = errors.New("no chain transaction requires confirmation work")

type Processor struct {
	db       *gorm.DB
	workerID string
}

func NewProcessor(db *gorm.DB, workerID string) (*Processor, error) {
	workerID = strings.TrimSpace(workerID)
	if db == nil || workerID == "" || len(workerID) > 255 {
		return nil, errors.New("confirmation processor requires a database and canonical worker ID")
	}
	return &Processor{db: db, workerID: workerID}, nil
}

// ProcessNext locks and advances one transaction. SKIP LOCKED makes concurrent
// replicas cooperate without an external queue.
//
// Work that follows the scanner's cursor runs under the checkpoint lock, in
// one transaction. A confirmed transaction whose ownership link arrived late
// is looked for only when that finds nothing, in a transaction of its own:
// that search reads the chain's whole ownership history, needs nothing from
// the checkpoint, and must not hold it while it runs.
func (p *Processor) ProcessNext(ctx context.Context, blockchainID uuid.UUID, checkpointStream string, skip ...uuid.UUID) error {
	if p == nil || p.db == nil || blockchainID == uuid.Nil || strings.TrimSpace(checkpointStream) == "" {
		return errors.New("invalid confirmation processing request")
	}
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
		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		if transaction.State == models.ChainTransactionStateReverted {
			return decisionError(transaction.ID, p.ReverseReorgTx(ctx, tx, transaction.ID, now))
		}
		return decisionError(transaction.ID, p.advanceTx(ctx, tx, &transaction, checkpoint, continuousPosition, now))
	})
	if !errors.Is(err, ErrNoTransaction) {
		return err
	}
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		transaction, err := claimTransaction(tx, skip, lateLinkClaim(blockchainID))
		if err != nil {
			return err
		}
		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		return decisionError(transaction.ID, p.materializeConfirmedEffects(ctx, tx, &transaction, now))
	})
}

func decisionError(transactionID uuid.UUID, err error) error {
	if err == nil {
		return nil
	}
	return &TransactionError{TransactionID: transactionID, Err: err}
}

// claim is one candidate predicate over chain_transactions. Each one is its
// own statement, keyed on the state column, so idx_chain_transactions_state
// bounds it to the rows in that state. Folded into one OR they were unbounded:
// an OR across states is the whole chain, and the correlated ownership union
// then ran once per confirmed row on every cycle, under the checkpoint lock.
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

// cursorClaims are the transactions the checkpoint has moved past, in the
// order they are served: a transaction still counting confirmations, then a
// reverted one whose postings were never reversed.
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

// lateLinkClaim finds a confirmed transaction with an owned effect nobody has
// posted. An ownership link may arrive after the transaction confirmed — sweep
// settlement links the treasury leg once the sweep has landed — and nothing
// else ever revisits a confirmed transaction, so without this the effect it
// could not attribute is dropped permanently and silently.
//
// The ownership union is scoped to the chain, not correlated to the row, so
// it is evaluated once per claim as a set and the row scan is a membership
// test against its result. That is one pass over the chain's history per
// caught-up cycle rather than one per confirmed row.
//
// ponytail: still O(history) when caught up. The upgrade path, when a chain is
// large enough to notice, is a materialization watermark column invalidated
// by triggers on the link tables (a migration), not a time bound — a time
// bound reintroduces the silent drop for anything older than it.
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

// skipArray renders the parked ids as a uuid[] literal. A Go slice cannot be
// bound: GORM expands it into a value list, and an empty one into (NULL),
// which filters every row out.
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

// loadCheckpoint reads the cursor a decision is computed from and holds it
// for the rest of the transaction. The lock is KEY SHARE, the weakest there
// is, and that is exactly enough: the scanner rewinds and commits blocks under
// lockLease's FOR UPDATE, which KEY SHARE refuses, so neither can land under a
// decision computed from the old cursor. What it must NOT refuse is the
// scanner's lease claim — an UPDATE of non-key columns, taken SKIP LOCKED —
// because a claim that finds this row locked reads it as another replica's
// lease and drains nothing. FOR SHARE did refuse it, and with a backlog the
// worker held it almost continuously.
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
	if err := p.materializeConfirmedEffects(ctx, tx, transaction, now); err != nil {
		return err
	}
	if err := p.resolveOutboundCanonicalReorg(ctx, tx, transaction, now); err != nil {
		return err
	}
	if err := p.resolveSweepCanonicalReorg(ctx, tx, transaction, now); err != nil {
		return err
	}
	return p.appendStatusOutbox(tx, transaction, "transaction.confirmed", models.ChainTransactionStateConfirmed, now)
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
	ProjectID    uuid.UUID              `gorm:"column:project_id"`
	BlockchainID uuid.UUID              `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID              `gorm:"column:chain_asset_id"`
	Amount       string                 `gorm:"column:amount"`
	Kind         models.ChainEffectKind `gorm:"column:kind"`
	EffectiveAt  time.Time              `gorm:"column:effective_at"`
	EffectIndex  int                    `gorm:"column:effect_index"`
}

// ownedConfirmedEffectsQuery resolves which effects a project owns. scope is
// the predicate on `event` that picks the transactions: materialization binds
// one transaction, the late-link claim binds the whole chain. Both render the
// same text because they must agree exactly — a claim predicate wider than
// materialization re-claims a transaction whose remaining effects nobody owns,
// forever, and a narrower one never reaches the effect it would have posted.
//
// Ownership is the union of three disjoint sources. The first is ordinary
// deposit-wallet custody. The second and third admit the counterparty side of
// a sweep — EVM-shaped and Bitcoin-shaped respectively — because the treasury
// is a signer address, never a deposit wallet, so without them its credit
// would be silently dropped and a sweep would leave the project ledger short
// by its own principal.
//
// Disjointness is what keeps this safe, and it holds on two levels. The first
// branch requires wallet ownership and the other two require its absence, so
// no non-sweep transaction changes behaviour. Between the sweep branches, a
// transaction is linked by one lane or the other and never both — they are
// written by different chains' workers into different tables. So a single
// effect can never be claimed twice, which matters because each claim is a
// posting and a duplicate posting is money invented.
// ownedTransactionAmounts sums what one project's own effects moved in a
// transaction, per asset. It reads the same ownership rule materialisation
// uses, so the event cannot describe a movement the ledger did not post.
func ownedTransactionAmounts(
	tx *gorm.DB, transactionID, projectID uuid.UUID,
) ([]map[string]string, error) {
	var rows []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       string    `gorm:"column:amount"`
	}
	// The ownership query is a UNION of three branches and names the
	// transaction once per branch, so the id is bound as many times as the
	// template actually asks for it rather than as many as it looks like.
	inner := ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")
	arguments := make([]any, 0, strings.Count(inner, "?")+1)
	for range strings.Count(inner, "?") {
		arguments = append(arguments, transactionID)
	}
	arguments = append(arguments, projectID)
	query := fmt.Sprintf(`
		SELECT owned.chain_asset_id, SUM(owned.amount::numeric)::text AS amount
		  FROM (%s) AS owned
		 WHERE owned.project_id = ?
		   AND owned.kind <> 'fee'
		 GROUP BY owned.chain_asset_id
		 ORDER BY owned.chain_asset_id
	`, inner)
	if err := tx.Raw(query, arguments...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load owned transaction amounts: %w", err)
	}
	amounts := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		amounts = append(amounts, map[string]string{
			"chain_asset_id": row.ChainAssetID.String(),
			"amount":         row.Amount,
		})
	}
	return amounts, nil
}

func ownedConfirmedEffectsQuery(scope string) string {
	return fmt.Sprintf(`
		SELECT effect.id AS effect_id, deposit.project_id,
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
		  ON visibility.project_id = deposit.project_id
		 AND visibility.chain_transaction_id = event.chain_transaction_id
		 AND visibility.blockchain_id = event.blockchain_id
		WHERE %[1]s
		  AND event.status = 'canonical'
		  AND event.finality IN ('confirmed', 'finalized')
		  AND effect.wallet_id IS NOT NULL
		UNION ALL
		SELECT effect.id AS effect_id, link.project_id,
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
		  ON visibility.project_id = link.project_id
		 AND visibility.chain_transaction_id = event.chain_transaction_id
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
		SELECT effect.id AS effect_id, bitcoin_link.project_id,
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
		  ON visibility.project_id = bitcoin_link.project_id
		 AND visibility.chain_transaction_id = event.chain_transaction_id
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
		SELECT effect_id, project_id, blockchain_id, chain_asset_id,
		       amount, kind, effective_at, effect_index
		  FROM (%s) AS owned
		 ORDER BY project_id, effect_index, effect_id
	`, ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")), transaction.ID, transaction.ID, transaction.ID).Scan(&effects).Error; err != nil {
		return fmt.Errorf("load confirmed controlled effects: %w", err)
	}
	reapplicationAudits := make(map[uuid.UUID]uuid.UUID)
	for _, effect := range effects {
		account, err := ensureProjectAccount(tx, effect, now)
		if err != nil {
			return err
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
			return fmt.Errorf("load confirmed effect posting amount: %w", err)
		}
		if exactAmount.IsZero() {
			return errors.New("confirmed chain effect has a zero posting amount")
		}
		posting := models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: account.ID,
			ProjectID: effect.ProjectID, BlockchainID: effect.BlockchainID, ChainAssetID: effect.ChainAssetID,
			Direction: direction, Amount: exactAmount, RawAmount: amount,
			Role: role, SourceType: models.ProjectAssetPostingSourceChainEffect,
			ChainEffectID: &effect.EffectID, CreatedBy: p.workerID,
			EffectiveAt: effect.EffectiveAt.UTC(), CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&posting).Error; err != nil {
			return fmt.Errorf("insert confirmed effect posting: %w", err)
		}

		var root models.ProjectAssetPosting
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("chain_effect_id = ?", effect.EffectID).First(&root).Error; err != nil {
			return fmt.Errorf("lock confirmed effect posting root: %w", err)
		}
		if err := validateChainEffectPostingRoot(root, account, effect, direction, role, exactAmount); err != nil {
			return err
		}
		leaf, err := lockPostingChainLeaf(tx, root)
		if err != nil {
			return err
		}
		if leaf.Direction == root.Direction {
			continue
		}
		auditID, ok := reapplicationAudits[effect.ProjectID]
		if !ok {
			auditID, err = appendChainEffectCycleAudit(
				tx, p.workerID, effect.ProjectID, transaction.ID, transaction.TxHash,
				transaction.InclusionBlockHash, "ledger.chain_effects.reapplied",
				"canonical_chain_reinclusion", now,
			)
			if err != nil {
				return err
			}
			reapplicationAudits[effect.ProjectID] = auditID
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("reapply confirmed chain effect: %w", err)
		}
	}
	// A project whose ownership link arrived after confirmation has just been
	// credited, and would otherwise never be told: the confirmation event was
	// emitted when the transaction confirmed, for whoever was visible THEN.
	// Re-emitting is safe because the outbox deduplicates per transaction,
	// status, scope and project, so everyone who already has the event keeps
	// exactly one.
	return p.appendStatusOutbox(
		tx, transaction, "transaction.confirmed", models.ChainTransactionStateConfirmed, now)
}

func ensureProjectAccount(tx *gorm.DB, effect confirmedEffectRow, now time.Time) (models.ProjectAssetAccount, error) {
	record := models.ProjectAssetAccount{
		ID: uuid.New(), ProjectID: effect.ProjectID, BlockchainID: effect.BlockchainID,
		ChainAssetID: effect.ChainAssetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return models.ProjectAssetAccount{}, fmt.Errorf("ensure project asset account: %w", err)
	}
	var account models.ProjectAssetAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("project_id = ? AND chain_asset_id = ?", effect.ProjectID, effect.ChainAssetID).
		First(&account).Error; err != nil {
		return models.ProjectAssetAccount{}, fmt.Errorf("load project asset account: %w", err)
	}
	if account.BlockchainID != effect.BlockchainID || account.Status == models.ProjectAssetAccountStatusClosed {
		return models.ProjectAssetAccount{}, errors.New("project asset account is closed or belongs to another network")
	}
	return account, nil
}

// ReverseReorgTx exactly inverts every confirmed posting for a reverted chain
// transaction. Scanner reorg code can call this inside its own block rollback
// transaction so spendable balance and canonicality change atomically.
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
		ORDER BY posting.project_id, posting.id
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
		auditID, ok := audits[original.ProjectID]
		if !ok {
			auditID, err = appendChainEffectCycleAudit(
				tx, p.workerID, original.ProjectID, transactionID, original.TxHash, nil,
				"ledger.chain_effects.reversed", "canonical_chain_reorg", now,
			)
			if err != nil {
				return err
			}
			audits[original.ProjectID] = auditID
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("insert reorg reversal posting: %w", err)
		}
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
	type visibility struct{ ProjectID uuid.UUID }
	var projects []visibility
	if err := tx.Table("project_chain_transactions").Select("project_id").
		Where("chain_transaction_id = ?", transaction.ID).Order("project_id").Scan(&projects).Error; err != nil {
		return fmt.Errorf("load transaction visibility for outbox: %w", err)
	}
	if len(projects) == 0 {
		return nil
	}
	scope, payloadCoordinate, err := statusOutboxScope(tx, transaction, status)
	if err != nil {
		return err
	}
	for _, project := range projects {
		payload := map[string]any{
			"transaction_id": transaction.ID.String(), "network_id": transaction.BlockchainID.String(),
			"tx_hash": transaction.TxHash, "status": string(status),
		}
		for key, value := range payloadCoordinate {
			payload[key] = value
		}
		// What moved, for THIS project only. Without it a merchant receiving
		// the event still has to call back to learn what was paid, which is the
		// round trip the event exists to remove. Scoped per project because two
		// projects can own different effects of one transaction.
		amounts, err := ownedTransactionAmounts(tx, transaction.ID, project.ProjectID)
		if err != nil {
			return err
		}
		if len(amounts) > 0 {
			payload["amounts"] = amounts
		}
		payloadBytes, _ := json.Marshal(payload)
		record := models.OutboxEvent{
			ID: uuid.New(), ProjectID: &project.ProjectID,
			DeduplicationKey: "chain-transaction:" + transaction.ID.String() + ":" + string(status) + ":" + scope + ":" + project.ProjectID.String(),
			EventType:        eventType, AggregateType: "chain_transaction", AggregateID: transaction.ID.String(),
			SchemaVersion: 1, Payload: datatypes.JSON(payloadBytes), OccurredAt: now, AvailableAt: now, CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
			return fmt.Errorf("append transaction status outbox: %w", err)
		}
	}
	return nil
}

func statusOutboxScope(
	tx *gorm.DB,
	transaction *models.ChainTransaction,
	status models.ChainTransactionState,
) (string, map[string]string, error) {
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
		payload := map[string]string{
			"inclusion_block_hash":    *transaction.InclusionBlockHash,
			"canonicality_generation": fmt.Sprintf("%d", canonicalityGeneration),
		}
		generation, found, err := latestOutboundReorgGeneration(tx, transaction.ID, false)
		if err != nil {
			return "", nil, err
		}
		if found {
			payload["reorg_generation"] = fmt.Sprintf("%d", generation)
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
	payload := map[string]string{
		"former_inclusion_block_hash": coordinate.BlockHash,
		"canonicality_generation":     fmt.Sprintf("%d", canonicalityGeneration),
	}
	generation, found, err := latestOutboundReorgGeneration(tx, transaction.ID, true)
	if err != nil {
		return "", nil, err
	}
	if found {
		payload["reorg_generation"] = fmt.Sprintf("%d", generation)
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

// latestOutboundReorgGeneration distinguishes later canonicality cycles that
// reuse the same block hash. The current unresolved case owns a reverted
// event; the latest case owns a subsequent confirmed observation even when it
// remains operator-fenced instead of automatically resolving.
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

func databaseTime(tx *gorm.DB) (time.Time, error) {
	var row struct {
		Now time.Time `gorm:"column:now"`
	}
	if err := tx.Raw("SELECT clock_timestamp() AS now").Scan(&row).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	if row.Now.IsZero() {
		return time.Time{}, errors.New("database returned zero time")
	}
	return row.Now.UTC(), nil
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
