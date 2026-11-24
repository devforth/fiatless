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
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmations"
	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/tasks"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrNoTransaction = errors.New("no chain transaction requires confirmation work")

// The transaction was claimed; its write outlasted the run and the lease after it, so the database, not the node, was slow.
var ErrWriteInterrupted = errors.New("confirmation write outlasted its lease")

// How long a claimed transaction's write may outlast the run: a payment split into thousands of transfers posts in
// seconds, not inside a 4 s EVM run. One with more effects gets effectWriteBudget each, an effect and its posting at the
// scanner's 1 ms a row, so the densest transaction a network allows is written on any network.
const (
	defaultWriteLease = 15 * time.Second
	effectWriteBudget = 2 * time.Millisecond
)

// A cut write waits behind younger work for 1, 2, 4, 8, then 16 minutes, or until nothing younger is claimable.
const (
	firstDeferral = time.Minute
	lastDeferral  = 16 * time.Minute
)

// Each cut of a transaction's write doubles its next write's lease, up to the scanner's reorg fence wait: the write
// holds the checkpoint shared, so a grown one never holds a reorg's fence longer than one its effects size.
const maximumWriteLease = scan.ReorgFenceWaitTimeout

type deferral struct {
	until time.Time
	wait  time.Duration
	cuts  int
}

// The pending transaction a network's cursor claim took last, and the checkpoint reading it took it at.
type claimCursor struct {
	createdAt time.Time
	id        uuid.UUID
	at        claimReading
}

// A cursor claim's inputs (pendingClaim's arguments).
type claimReading struct {
	position int64
	stale    bool
	lag      *int64
	observed time.Time
}

func (r claimReading) same(other claimReading) bool {
	return r.position == other.position && r.stale == other.stale && r.observed.Equal(other.observed) &&
		(r.lag == nil) == (other.lag == nil) && (r.lag == nil || *r.lag == *other.lag)
}

type Processor struct {
	db       *gorm.DB
	workerID string
	// The deepest reorg the network's scanner follows: a Bitcoin custody reading sits below it.
	reorgDepth uint64
	writeLease time.Duration
	// Queued transactions read per late work chunk (late_work.go).
	lateChunk atomic.Int64
	mu        sync.Mutex
	deferred  map[uuid.UUID]deferral
	cursors   map[uuid.UUID]claimCursor
	// Where each network's walk of the late work queue stopped.
	lateAfter map[uuid.UUID]lateWorkPosition
	// When each network's late work last had its turn (lateWorkShare).
	lateTurn map[uuid.UUID]time.Time
	// Late turns in a row each network's due treasury gate found the count key held (lockGate).
	gateBusy map[uuid.UUID]int
	// See AnnounceEveryPayout.
	everyPayout bool
}

// Zero leaves a Bitcoin custody reading to the confirmation policy's count alone.
func (p *Processor) FollowReorgsTo(depth uint64) { p.reorgDepth = depth }

// For a runtime whose payout lane links a payout as its transaction confirms (EVM): each payout's transaction is
// announced, late when held. Otherwise a lane links its payout as it settles (the shared outbound lane), and only a
// transaction a payout shares with the install's own customers is announced.
func (p *Processor) AnnounceEveryPayout() { p.everyPayout = true }

func NewProcessor(db *gorm.DB, workerID string) (*Processor, error) {
	workerID = strings.TrimSpace(workerID)
	if db == nil || workerID == "" || len(workerID) > 255 {
		return nil, errors.New("confirmation processor requires a database and canonical worker ID")
	}
	processor := &Processor{db: db, workerID: workerID, writeLease: defaultWriteLease}
	processor.lateChunk.Store(64)
	return processor, nil
}

// The transactions to pass over now; one whose deferral ended a long while ago is forgotten.
func (p *Processor) passedOver(now time.Time) []uuid.UUID {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []uuid.UUID
	for id, deferred := range p.deferred {
		if now.Before(deferred.until) {
			ids = append(ids, id)
		} else if now.Sub(deferred.until) > lastDeferral {
			delete(p.deferred, id)
		}
	}
	return ids
}

// Passes the transaction over for twice its last wait, from firstDeferral to lastDeferral; returns until when.
func (p *Processor) deferWrite(id uuid.UUID, now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deferred == nil {
		p.deferred = map[uuid.UUID]deferral{}
	}
	deferred := p.deferred[id]
	deferred.wait = min(max(2*deferred.wait, firstDeferral), lastDeferral)
	deferred.until = now.Add(deferred.wait)
	deferred.cuts++
	p.deferred[id] = deferred
	return deferred.until
}

// The writes of the transaction a lease cut since one last finished.
func (p *Processor) writeCuts(id uuid.UUID) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deferred[id].cuts
}

// The network's cursor at this reading; none at another, so claims start from the oldest again.
func (p *Processor) cursor(blockchainID uuid.UUID, at claimReading) *claimCursor {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cursor, ok := p.cursors[blockchainID]; ok && cursor.at.same(at) {
		return &cursor
	}
	return nil
}

// The next cursor claim continues after a pending transaction claimed now, and starts from the oldest once none is.
func (p *Processor) moveCursor(blockchainID uuid.UUID, at claimReading, transaction models.ChainTransaction, err error) {
	pending := err == nil && (transaction.State == models.ChainTransactionStateDetected ||
		transaction.State == models.ChainTransactionStateConfirming)
	if err != nil && !errors.Is(err, ErrNoTransaction) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !pending {
		delete(p.cursors, blockchainID)
		return
	}
	if p.cursors == nil {
		p.cursors = map[uuid.UUID]claimCursor{}
	}
	p.cursors[blockchainID] = claimCursor{createdAt: transaction.CreatedAt, id: transaction.ID, at: at}
}

// The late claims run when cursor work finds nothing, and first once their turn is due (lateWorkShare); they read the
// queue of what changed (late_work.go). Claims end with the run (ctx); a claimed transaction's write runs on write,
// which outlasts it by the write lease.
func (p *Processor) ProcessNext(ctx context.Context, blockchainID uuid.UUID, checkpointStream string, skip ...uuid.UUID) error {
	if p == nil || p.db == nil || blockchainID == uuid.Nil || strings.TrimSpace(checkpointStream) == "" {
		return errors.New("invalid confirmation processing request")
	}
	passed := p.passedOver(time.Now())
	err := p.processNext(ctx, blockchainID, checkpointStream, slices.Concat(skip, passed))
	if len(passed) > 0 && errors.Is(err, ErrNoTransaction) {
		return p.processNext(ctx, blockchainID, checkpointStream, skip)
	}
	return err
}

func (p *Processor) processNext(ctx context.Context, blockchainID uuid.UUID, checkpointStream string, skip []uuid.UUID) error {
	write, cancelWrite := p.writeContext(ctx)
	defer cancelWrite()
	// Every head reading makes each pending transaction claimable again, so a stream of them would never leave the
	// late work its turn: it goes first once due, its walk bounded to about a chunk.
	if p.lateTurnDue(blockchainID, time.Now()) {
		walk, cancelWalk := context.WithTimeout(ctx, lateWorkReserve+lateWorkTarget)
		err := p.late(ctx, walk, write, blockchainID, skip)
		cancelWalk()
		if !errors.Is(err, ErrNoTransaction) {
			return err
		}
	}
	var claimed uuid.UUID
	err := p.transaction(write, func(tx *gorm.DB) error {
		run := tx.WithContext(ctx)
		checkpoint, err := loadCheckpoint(run, blockchainID, checkpointStream)
		if err != nil {
			return err
		}
		continuousPosition, err := checkpoint.continuousPosition()
		if err != nil {
			return err
		}
		at := readingOf(checkpoint, continuousPosition)
		transaction, err := claimTransaction(run, skip,
			cursorClaims(blockchainID, checkpoint, continuousPosition, p.cursor(blockchainID, at))...)
		p.moveCursor(blockchainID, at, transaction, err)
		if err != nil {
			return err
		}
		claimed = transaction.ID
		if err := write.fit(tx, transaction.ID, p.writeCuts(transaction.ID)); err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if transaction.State == models.ChainTransactionStateReverted {
			return p.ReverseReorgTx(write, tx, transaction.ID, now)
		}
		return p.advanceTx(write, tx, &transaction, checkpoint, continuousPosition, now)
	})
	if !errors.Is(err, ErrNoTransaction) {
		return p.decisionError(claimed, write, err)
	}
	return p.late(ctx, ctx, write, blockchainID, skip)
}

// The late work comes back first once this long has passed since its last turn ended: while pending transactions
// wait, its turns of about a chunk's time (lateWorkTarget) take at most about a third of the lane.
const lateWorkShare = time.Second

func (p *Processor) lateTurnDue(blockchainID uuid.UUID, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.lateTurn[blockchainID]
	if !ok {
		// A processor's first second goes to what is pending, as a run did before the late work had a turn.
		if p.lateTurn == nil {
			p.lateTurn = map[uuid.UUID]time.Time{}
		}
		p.lateTurn[blockchainID] = now
		return false
	}
	return now.Sub(last) >= lateWorkShare
}

// The late work, then the treasury gate; ErrNoTransaction when neither had anything. walk bounds the late walk alone:
// a chunk started finishes under write, and the gate runs in ctx.
func (p *Processor) late(ctx, walk context.Context, write *writeBudget, blockchainID uuid.UUID, skip []uuid.UUID) error {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.lateTurn == nil {
			p.lateTurn = map[uuid.UUID]time.Time{}
		}
		p.lateTurn[blockchainID] = time.Now()
	}()
	claimed, err := p.lateWork(walk, write, blockchainID, skip)
	if errors.Is(err, errLateWorkDeferred) {
		return ErrNoTransaction
	}
	if !errors.Is(err, ErrNoTransaction) {
		return p.decisionError(claimed, write, err)
	}
	// Last, so a catch-up never delays late claims.
	opened, err := p.openTreasuryGate(ctx, blockchainID)
	if err != nil {
		return err
	}
	if opened {
		return nil
	}
	return ErrNoTransaction
}

// Home's custody against the ledger, and the Count's evaluation of it: its own task, as its reads grow with the
// treasury's postings, so a cut shows in that task's health and never in the money lane's.
func (p *Processor) EvaluateCustody(ctx context.Context, blockchainID uuid.UUID) error {
	return treasurycustody.EvaluateDue(ctx, p.db, blockchainID, PostingPaths(), p.reorgDepth)
}

// A reading is evaluated again after half a minute, so each run has that long. Optional: a missed evaluation moves no
// money, while its failures still reach task_health and the alerts.
const CustodyEvaluationInterval = 30 * time.Second

func CustodyTask(name string, processor *Processor, blockchainID uuid.UUID) tasks.Task {
	cycle := CustodyEvaluationInterval
	return tasks.Task{
		Name: name, Timeout: cycle, CycleDelay: &cycle, Optional: true,
		Do: func(ctx context.Context) error { return processor.EvaluateCustody(ctx, blockchainID) },
	}
}

// A payout linked as it settles: its transaction once a deposit made it the install's own, once announced already (a
// revert), or when it paid one of the install's customer addresses, which its transfer may have missed. The customer
// by address alone: with the network inside, stale statistics read every wallet of the network.
const settledPayoutAnnounced = `role.role <> 'withdrawal' OR EXISTS (
	SELECT 1 FROM outbox_events AS told
	 WHERE told.aggregate_type = 'chain_transaction' AND told.aggregate_id = landed.id::text OFFSET 0) OR EXISTS (
	SELECT 1 FROM withdrawals AS paid
	 CROSS JOIN LATERAL (
	       SELECT customer.blockchain_id FROM deposit_wallets AS customer
	        WHERE customer.address = paid.destination_address OFFSET 0) AS customer
	 WHERE paid.id = intent.withdrawal_id AND customer.blockchain_id = paid.blockchain_id OFFSET 0)`

// A queued transaction's announcement the confirming step held or could not see: a payout's transaction, linked, not yet
// announced in its generation (the announcement's own key) and no longer held. Each row by key: an idle run once read
// every payout of the network here, and an EXISTS without OFFSET 0 is hashed or joined over its whole table per chunk.
// The first argument says whether every payout is announced (AnnounceEveryPayout).
var latePayoutAnnouncement = fmt.Sprintf(`
	SELECT true AS found
	  FROM (SELECT landed.id, landed.blockchain_id, landed.tx_hash, landed.inclusion_block_hash,
	               landed.canonicality_generation
	          FROM chain_transactions AS landed WHERE landed.id = picked.id OFFSET 0) AS landed
	 CROSS JOIN LATERAL (%s) AS intent
	 CROSS JOIN LATERAL (
	       SELECT role.role FROM project_chain_transaction_roles AS role
	        WHERE role.chain_transaction_id = landed.id OFFSET 0) AS role
	 WHERE picked.confirmed AND intent.blockchain_id = landed.blockchain_id AND (?::boolean OR %s)
	   AND NOT EXISTS (
	       SELECT 1 FROM outbox_events AS announced
	        WHERE announced.deduplication_key = 'chain-transaction:' || landed.id::text || ':confirmed:' ||
	              landed.inclusion_block_hash || ':canonicality-generation:' || landed.canonicality_generation::text
	       OFFSET 0)
	   AND NOT %s
	 LIMIT 1`, intentsByHash("landed"), settledPayoutAnnounced, fmt.Sprintf(payoutHold, "landed"))

// The signed intents of a transaction's (alias's) hash, on any network: by hash alone (migration 142), as by network and
// hash a planner on statistics from a young network read every intent of the network through the index of their bytes.
func intentsByHash(alias string) string {
	return `SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	         WHERE intent.tx_hash = ` + alias + `.tx_hash OFFSET 0`
}

// An unadopted payout, or one settling a short or unclear transfer, holds its transaction's (%[1]s) confirmation. Each
// payout by its key: with the network inside, the network's open payouts were read for each.
var payoutHold = `EXISTS (
	SELECT 1
	  FROM (` + intentsByHash("%[1]s") + `) AS intent
	 CROSS JOIN LATERAL (
	       SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.status FROM withdrawals AS withdrawal
	        WHERE withdrawal.id = intent.withdrawal_id OFFSET 0) AS withdrawal
	 WHERE intent.blockchain_id = %[1]s.blockchain_id AND withdrawal.blockchain_id = intent.blockchain_id
	   AND (withdrawal.status IN ('queued', 'signing', 'broadcast') OR (withdrawal.status = 'confirming' AND
	        public.withdrawal_transfer_movement(withdrawal.id, %[1]s.id) IN ('short', 'unclear')))
	OFFSET 0)`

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
func (p *Processor) decisionError(claimed uuid.UUID, write *writeBudget, err error) error {
	if claimed == uuid.Nil {
		return err
	}
	if err == nil {
		p.mu.Lock()
		delete(p.deferred, claimed)
		p.mu.Unlock()
		return nil
	}
	if errors.Is(context.Cause(write), context.DeadlineExceeded) {
		until := p.deferWrite(claimed, time.Now())
		err = fmt.Errorf("%w: it was claimed, but its write did not finish inside the run and the %s lease after it "+
			"(database load or lock waits, not the node); younger transactions confirm first, and it is written "+
			"again under a %s lease once none waits, at the latest from %s UTC: %w", ErrWriteInterrupted, write.lease,
			min(2*write.lease, max(write.lease, maximumWriteLease)), until.UTC().Format(time.TimeOnly), err)
	}
	return &TransactionError{TransactionID: claimed, Err: err}
}

// The lane reads one transaction or one treasury's history at a time: JIT would compile for longer than that runs.
func (p *Processor) transaction(ctx context.Context, work func(tx *gorm.DB) error) error {
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL jit = off").Error; err != nil {
			return fmt.Errorf("plan the confirmation without JIT: %w", err)
		}
		return work(tx)
	})
}

// A claimed transaction's write: it outlasts the run by the write lease, or by its effects' budget once fit finds that
// longer, and a shutdown still stops it.
type writeBudget struct {
	context.Context
	deadline time.Time
	lease    time.Duration
	timer    *time.Timer
}

// Lifts only the run's deadline: past any lease, the timer ends the write at its own.
func (p *Processor) writeContext(ctx context.Context) (*writeBudget, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		write, cancel := context.WithCancel(ctx)
		return &writeBudget{Context: write, lease: p.writeLease}, cancel
	}
	lifted, release := tasks.Lift(ctx, deadline.Add(24*time.Hour))
	write, cut := context.WithCancelCause(lifted)
	budget := &writeBudget{Context: write, deadline: deadline, lease: p.writeLease}
	budget.timer = time.AfterFunc(time.Until(deadline.Add(p.writeLease)), func() { cut(context.DeadlineExceeded) })
	return budget, func() { budget.timer.Stop(); release() }
}

// Moves the write's end to fit the claimed transaction's effects, as the scanner sizes a block's write by its rows,
// doubled for each earlier write of it a lease cut (cuts).
func (w *writeBudget) fit(tx *gorm.DB, transactionID uuid.UUID, cuts int) error {
	if w.timer == nil {
		return nil
	}
	var effects int64
	if err := tx.Raw(`
		SELECT count(*)
		  FROM (SELECT event.id FROM chain_events AS event WHERE event.chain_transaction_id = ? OFFSET 0) AS event
		 CROSS JOIN LATERAL (SELECT 1 FROM chain_effects AS effect WHERE effect.event_id = event.id OFFSET 0) AS effect`,
		transactionID).Scan(&effects).Error; err != nil {
		return fmt.Errorf("count the claimed transaction's effects: %w", err)
	}
	sized := max(w.lease, time.Duration(effects)*effectWriteBudget)
	lease := sized
	for range cuts {
		lease = min(2*lease, max(sized, maximumWriteLease))
	}
	if lease > w.lease {
		w.lease = lease
		w.timer.Reset(time.Until(w.deadline.Add(lease)))
	}
	return nil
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

const pendingClaim = `
				state IN ('detected', 'confirming') AND (
					processed_position IS DISTINCT FROM ? OR
					scanner_stale IS DISTINCT FROM ? OR
					scanner_lag IS DISTINCT FROM ? OR
					confirmation_calculated_at < ?
				)`

func readingOf(checkpoint checkpointSnapshot, continuousPosition int64) claimReading {
	return claimReading{position: continuousPosition, stale: checkpoint.ScannerStale, lag: checkpoint.ScannerLag,
		observed: checkpoint.NodeHeadsObservedAt}
}

// Pending ones after the last claimed at this reading, then the oldest: an open snapshot keeps dead rows before it.
func cursorClaims(
	blockchainID uuid.UUID, checkpoint checkpointSnapshot, continuousPosition int64, after *claimCursor,
) []claim {
	pending := []any{blockchainID, continuousPosition, checkpoint.ScannerStale, checkpoint.ScannerLag,
		checkpoint.NodeHeadsObservedAt}
	var claims []claim
	if after != nil {
		claims = append(claims, claim{
			sql:  fmt.Sprintf(claimSelect, pendingClaim+` AND (created_at, id) > (?, ?)`),
			args: append(slices.Clone(pending), after.createdAt, after.id),
		})
	}
	return append(claims,
		claim{sql: fmt.Sprintf(claimSelect, pendingClaim), args: pending},
		claim{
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
		})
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
	// A generation's first check; one it confirms goes straight to transaction.confirmed.
	if !confirmed && transaction.ProcessedPosition == nil {
		return appendDetectedOutbox(tx, transaction, updates, now)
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
	tx *gorm.DB, transactionID uuid.UUID, events string,
) ([]map[string]string, error) {
	var rows []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       string    `gorm:"column:amount"`
	}
	// The payout arm is getTransaction's: by the schema's outcome, one that failed or moved nothing paid no principal.
	// The treasury arm is too, and asks the transaction first, by key. Every placeholder names the transaction.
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
		       UNION ALL
		       SELECT effect.chain_asset_id, effect.amount
		         FROM (SELECT transaction.blockchain_id FROM chain_transactions AS transaction
		                WHERE transaction.id = ? AND %s OFFSET 0) AS transaction
		        -- Its events hang on the answer, so no plan reads them before it.
		        CROSS JOIN LATERAL (
		              SELECT event.id FROM chain_events AS event
		               WHERE %s AND event.blockchain_id = transaction.blockchain_id OFFSET 0) AS event
		        CROSS JOIN LATERAL (
		              SELECT effect.* FROM chain_effects AS effect WHERE effect.event_id = event.id OFFSET 0) AS effect
		        WHERE %s
		       ) AS movement
		 GROUP BY movement.chain_asset_id
		 ORDER BY movement.chain_asset_id
	`, ownedEffectsQuery(events), sqlfrag.OutsideTransferIntoTheTreasury, events, sqlfrag.TreasuryLegOfAnOutsideTransfer)
	arguments := make([]any, 0, strings.Count(query, "?"))
	for range strings.Count(query, "?") {
		arguments = append(arguments, transactionID)
	}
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

// Materialisation, the late work and the custody check share this text, or the late work loops or misses effects.
// The UNION branches must stay disjoint: a duplicate row is a duplicate posting. The scope, on event, names the
// transaction: its events are read first, then each effect and its owner by key in fenced laterals, so stale statistics
// cannot drive every deposit wallet against the transaction's events.
func ownedConfirmedEffectsQuery(scope string) string {
	return ownedEffectsQuery(scope + settledEvents)
}

const settledEvents = ` AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')`

// What a confirmation would promote now: the live events at the transaction's inclusion (advanceTx's predicate).
const pendingEvents = `event.chain_transaction_id = ? AND event.status <> 'orphaned'
		       AND (event.block_position, event.block_hash) =
		           (SELECT inclusion_position, inclusion_block_hash FROM chain_transactions WHERE id = ?)`

// The owned effects of the events the predicate picks.
func ownedEffectsQuery(events string) string {
	return fmt.Sprintf(`
		WITH event AS MATERIALIZED (
		    SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.event_time, event.block_position
		      FROM chain_events event
		     WHERE %[1]s
		), effect AS MATERIALIZED (
		    SELECT effect.*, event.chain_transaction_id, event.block_position,
		           COALESCE(event.event_time, clock_timestamp()) AS effective_at
		      FROM event
		     -- LIMIT 1: a transaction holds a row per role, and a second row would post every effect twice.
		     CROSS JOIN LATERAL (
		            SELECT 1 FROM project_chain_transaction_roles visibility
		             WHERE visibility.chain_transaction_id = event.chain_transaction_id
		               AND visibility.blockchain_id = event.blockchain_id
		            LIMIT 1) AS visibility
		     CROSS JOIN LATERAL (
		            SELECT effect.id, effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.kind,
		                   effect.effect_index, effect.wallet_id, effect.address
		              FROM chain_effects effect
		             WHERE effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		            OFFSET 0) AS effect
		)
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind, effect.effective_at,
		       effect.effect_index, effect.chain_transaction_id, effect.address, effect.block_position
		FROM effect
		-- By wallet_id alone: with the network inside, a planner without statistics reads every wallet of the
		-- network per effect through idx_deposit_wallets_activated.
		CROSS JOIN LATERAL (
		       SELECT deposit.blockchain_id, deposit.status FROM deposit_wallets deposit
		        WHERE deposit.wallet_id = effect.wallet_id
		       OFFSET 0) AS deposit
		WHERE effect.wallet_id IS NOT NULL
		  AND deposit.blockchain_id = effect.blockchain_id
		  AND deposit.status = 'active'
		UNION ALL
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind, effect.effective_at,
		       effect.effect_index, effect.chain_transaction_id, effect.address, effect.block_position
		FROM effect
		CROSS JOIN LATERAL (
		       SELECT link.source_address, link.destination_address FROM evm_sweep_transaction_links link
		        WHERE link.chain_transaction_id = effect.chain_transaction_id
		          AND link.blockchain_id = effect.blockchain_id
		       OFFSET 0) AS link
		WHERE effect.wallet_id IS NULL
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
		       effect.kind, effect.effective_at,
		       effect.effect_index, effect.chain_transaction_id, effect.address, effect.block_position
		FROM effect
		CROSS JOIN LATERAL (
		       SELECT bitcoin_link.address FROM bitcoin_sweep_transaction_links bitcoin_link
		        WHERE bitcoin_link.chain_transaction_id = effect.chain_transaction_id
		          AND bitcoin_link.blockchain_id = effect.blockchain_id
		          AND bitcoin_link.is_treasury
		       OFFSET 0) AS bitcoin_link
		WHERE effect.wallet_id IS NULL
		  -- No lower(), for the reason given above and more sharply here:
		  -- Bitcoin addresses are bech32 or base58check, both case
		  -- significant, and neither survives folding.
		  AND btrim(effect.address) = bitcoin_link.address
	`, events)
}

func (p *Processor) materializeConfirmedEffects(ctx context.Context, tx *gorm.DB, transaction *models.ChainTransaction, now time.Time) error {
	var effects []confirmedEffectRow
	if err := tx.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT effect_id, blockchain_id, chain_asset_id,
		       amount, kind, effective_at, effect_index
		  FROM (%s) AS owned
		 ORDER BY effect_index, effect_id
	`, ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")), transaction.ID).Scan(&effects).Error; err != nil {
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
	posted, err := p.postEffects(tx, effects, now)
	if err != nil {
		return err
	}
	// A posting a reorg reversed applies again, under one audit for the transaction.
	var reversed []models.ProjectAssetPosting
	for _, effect := range posted {
		if effect.leaf.Direction != effect.root.Direction {
			reversed = append(reversed, effect.leaf)
		}
	}
	if len(reversed) > 0 {
		auditID, err := appendChainEffectCycleAudit(
			tx, p.workerID, transaction.ID, transaction.TxHash,
			transaction.InclusionBlockHash, "ledger.chain_effects.reapplied",
			"canonical_chain_reinclusion", now,
		)
		if err != nil {
			return err
		}
		if err := appendExactPostingReversals(tx, p.workerID, reversed, auditID, now); err != nil {
			return fmt.Errorf("reapply confirmed chain effect: %w", err)
		}
	}
	if err := supersedeGapCredits(tx, p.workerID, transaction, now); err != nil {
		return err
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

type postedEffect struct{ root, leaf models.ProjectAssetPosting }

// An effect posts at most once (uq_project_asset_postings_effect). The statements do not grow with the effects;
// returns each distinct effect's posting root and the leaf of its reversal chain, in the effects' order.
func (p *Processor) postEffects(tx *gorm.DB, effects []confirmedEffectRow, now time.Time) ([]postedEffect, error) {
	accounts := make(map[uuid.UUID]models.ProjectAssetAccount)
	kept := make([]confirmedEffectRow, 0, len(effects))
	postings := make([]models.ProjectAssetPosting, 0, len(effects))
	ids := make([]uuid.UUID, 0, len(effects))
	seen := make(map[uuid.UUID]bool, len(effects))
	for _, effect := range effects {
		if seen[effect.EffectID] {
			continue
		}
		seen[effect.EffectID] = true
		account, ok := accounts[effect.ChainAssetID]
		if !ok {
			var err error
			if account, err = ensureProjectAccount(tx, effect, now); err != nil {
				return nil, err
			}
			accounts[effect.ChainAssetID] = account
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
			return nil, fmt.Errorf("load confirmed effect posting amount: %w", err)
		}
		if exactAmount.IsZero() {
			return nil, errors.New("confirmed chain effect has a zero posting amount")
		}
		kept = append(kept, effect)
		ids = append(ids, effect.EffectID)
		postings = append(postings, models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: account.ID,
			BlockchainID: effect.BlockchainID, ChainAssetID: effect.ChainAssetID,
			Direction: direction, Amount: exactAmount, RawAmount: amount,
			Role: role, SourceType: models.ProjectAssetPostingSourceChainEffect,
			ChainEffectID: &effect.EffectID, CreatedBy: p.workerID,
			EffectiveAt: effect.EffectiveAt.UTC(), CreatedAt: now,
		})
	}
	if len(postings) == 0 {
		return nil, nil
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).
		CreateInBatches(&postings, postingChunk).Error; err != nil {
		return nil, fmt.Errorf("insert confirmed effect posting: %w", err)
	}
	roots := make(map[uuid.UUID]models.ProjectAssetPosting, len(postings))
	locked := make([]models.ProjectAssetPosting, 0, len(postings))
	for chunk := range slices.Chunk(ids, postingChunk) {
		var found []models.ProjectAssetPosting
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("chain_effect_id IN ?", chunk).Order("id").Find(&found).Error; err != nil {
			return nil, fmt.Errorf("lock confirmed effect posting root: %w", err)
		}
		for _, root := range found {
			roots[*root.ChainEffectID] = root
		}
		locked = append(locked, found...)
	}
	leaves, err := lockPostingChainLeaves(tx, locked)
	if err != nil {
		return nil, err
	}
	posted := make([]postedEffect, len(postings))
	for index, posting := range postings {
		root, ok := roots[kept[index].EffectID]
		if !ok {
			return nil, fmt.Errorf("lock confirmed effect posting root: effect %s has none", kept[index].EffectID)
		}
		if err := validateChainEffectPostingRoot(root, accounts[kept[index].ChainAssetID], kept[index],
			posting.Direction, posting.Role, posting.Amount); err != nil {
			return nil, err
		}
		posted[index] = postedEffect{root: root, leaf: leaves[root.ID]}
	}
	return posted, nil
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
	// The scanner's transaction leaves JIT on, and stale statistics price these plans past its thresholds.
	if err := tx.WithContext(ctx).Exec("SET LOCAL jit = off").Error; err != nil {
		return fmt.Errorf("project the reorg without JIT: %w", err)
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
	roots := make([]models.ProjectAssetPosting, len(originals))
	for index, original := range originals {
		roots[index] = original.ProjectAssetPosting
	}
	leaves, err := lockPostingChainLeaves(tx, roots)
	if err != nil {
		return err
	}
	// A posting stands where its chain's leaf points the root's way; one already reversed is left.
	var standing []models.ProjectAssetPosting
	for _, root := range roots {
		if leaf := leaves[root.ID]; leaf.Direction == root.Direction {
			standing = append(standing, leaf)
		}
	}
	if len(standing) > 0 {
		auditID, err := appendChainEffectCycleAudit(
			tx, p.workerID, transactionID, originals[0].TxHash, nil,
			"ledger.chain_effects.reversed", "canonical_chain_reorg", now,
		)
		if err != nil {
			return err
		}
		if err := appendExactPostingReversals(tx, p.workerID, standing, auditID, now); err != nil {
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
			SELECT 1 FROM project_chain_transaction_roles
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

// A payment seen before its policy is met, naming whom its confirmation would credit; nothing is credited yet.
func appendDetectedOutbox(
	tx *gorm.DB, transaction *models.ChainTransaction, updates map[string]any, now time.Time,
) error {
	// No endpoint takes it: skip its statement, which costs the lane more than the check itself.
	var wanted bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM webhook_endpoints WHERE status = 'active' AND transaction_detected)`).
		Scan(&wanted).Error; err != nil {
		return fmt.Errorf("ask whether an endpoint takes transaction.detected: %w", err)
	}
	if !wanted {
		return nil
	}
	wallets, moved, err := paymentStatement(tx, transaction.ID, pendingEvents, false)
	if err != nil || wallets == nil {
		return err
	}
	if transaction.InclusionBlockHash == nil || strings.TrimSpace(*transaction.InclusionBlockHash) == "" {
		return errors.New("detected transaction status event has no inclusion block hash")
	}
	// The generation its confirmation or revert will carry.
	generation := transaction.CanonicalityGeneration + 1
	payload := map[string]any{
		"transaction_id": transaction.ID.String(), "network_id": transaction.BlockchainID.String(),
		"tx_hash": transaction.TxHash, "status": updates["state"], "wallets": wallets,
		"inclusion_block_hash": *transaction.InclusionBlockHash, "canonicality_generation": generation,
		"confirmations": map[string]any{
			"current": updates["current_confirmation_count"], "required": transaction.RequiredConfirmationCount,
			"remaining": updates["remaining_confirmation_count"], "progress_percent": updates["progress_percent"],
		},
	}
	if moved != nil {
		payload["amounts"] = moved
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode transaction.detected: %w", err)
	}
	record := models.OutboxEvent{
		ID: uuid.New(), DeduplicationKey: fmt.Sprintf("chain-transaction:%s:detected:%s:canonicality-generation:%d",
			transaction.ID, *transaction.InclusionBlockHash, generation),
		EventType: "transaction.detected", AggregateType: "chain_transaction", AggregateID: transaction.ID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payloadBytes), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&record).Error; err != nil {
		return fmt.Errorf("append transaction.detected outbox: %w", err)
	}
	return nil
}

type statusOutboxWallet struct {
	WalletID   string              `json:"wallet_id"`
	ExternalID string              `json:"external_id"`
	Amounts    []map[string]string `json:"amounts"`
}

// A late change of its customers or amounts repeats the generation's confirmation; a statement already sent is not.
// The generation's first confirmation takes key itself, the key latePayoutAnnouncement reads.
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
	return paymentStatement(tx, transactionID, "event.chain_transaction_id = ?"+settledEvents, true)
}

// The customers and amounts of the events picked; a confirmation stores its own-spend verdicts, a detection does not.
func paymentStatement(
	tx *gorm.DB, transactionID uuid.UUID, events string, store bool,
) (json.RawMessage, json.RawMessage, error) {
	amounts, err := ownedTransactionAmounts(tx, transactionID, events)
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
	inner := ownedEffectsQuery(events)
	// Every placeholder is the transaction: the payment's events, inner's, and its stored verdicts.
	arguments := make([]any, strings.Count(inner, "?")+2)
	for index := range arguments {
		arguments[index] = transactionID
	}
	kept := sqlfrag.StoreOwnSpends("judged")
	if !store {
		kept = "SELECT 1"
	}
	// Only the deposit-wallet branch owns an effect that names a wallet. Whether the payment's own wallet sent an asset is
	// asked once per asset, not once per customer or effect, among the payment's own events, and stored for the readers
	// that ask it by key; a verdict stored before is restated, so none outlives the confirmation that changed it.
	if err := tx.Raw(fmt.Sprintf(`
		WITH payment_event AS MATERIALIZED (
		     SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
		       FROM chain_events AS event WHERE event.chain_transaction_id = ?
		), credited AS MATERIALIZED (
		     SELECT deposit.id AS wallet_id, deposit.external_id, owned.chain_asset_id, owned.chain_transaction_id,
		            SUM(owned.amount::numeric) AS amount
		       FROM (%s) AS owned
		       JOIN chain_effects AS effect ON effect.id = owned.effect_id
		       JOIN deposit_wallets AS deposit
		         ON deposit.wallet_id = effect.wallet_id AND deposit.blockchain_id = effect.blockchain_id
		      WHERE owned.kind <> 'fee'
		      GROUP BY deposit.id, deposit.external_id, owned.chain_asset_id, owned.chain_transaction_id
		     HAVING SUM(owned.amount::numeric) > 0
		), judged AS MATERIALIZED (
		     SELECT paid.chain_asset_id, paid.chain_transaction_id, %s AS own
		       FROM (SELECT chain_asset_id, chain_transaction_id FROM credited
		             UNION
		             SELECT chain_asset_id, chain_transaction_id FROM own_spend_verdicts
		              WHERE chain_transaction_id = ?) AS paid
		       JOIN chain_transactions AS payment ON payment.id = paid.chain_transaction_id
		), kept AS (
		     %s
		)
		SELECT credited.wallet_id, credited.external_id, credited.chain_asset_id, credited.amount::text AS amount
		  FROM credited JOIN judged USING (chain_asset_id, chain_transaction_id)
		 WHERE NOT judged.own
		 ORDER BY credited.wallet_id, credited.chain_asset_id
	`, inner, sqlfrag.SentByOwnWalletAmong("payment", "paid.chain_asset_id", "payment_event"),
		kept), arguments...).Scan(&rows).Error; err != nil {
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
