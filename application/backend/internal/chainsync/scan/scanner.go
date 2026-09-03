package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maximumDefaultCleanupTimeout = 5 * time.Second

// ReorgFenceWaitTimeout is the shared upper bound for persisting the scanner's
// pre-rewind spend fence while a previously authorized network send drains.
// EVM outbound worker construction rejects broadcast budgets that do not leave
// its persistence safety margin strictly inside this duration.
const ReorgFenceWaitTimeout = 3 * time.Minute

var (
	ErrInvalidConfiguration = errors.New("invalid canonical live scanner configuration")
	ErrNotProvisioned       = errors.New("canonical live scanner checkpoint is not provisioned")
	ErrLeaseUnavailable     = errors.New("canonical live scanner lease is unavailable")
	// ErrAllowlistRevisionDrift means the durable checkpoint has adopted a
	// different asset allowlist revision than this process was pinned to at
	// construction. The scanner cannot simply continue: its decoder's token map
	// came from the old revision, so it would tag events with a revision the
	// checkpoint no longer claims. The process must be restarted to re-pin.
	//
	// This is deliberately NOT ErrLeaseUnavailable. That error means "another
	// replica holds the lease", which Drain treats as benign contention — and a
	// drift reported as contention freezes the cursor silently, with no halt,
	// no last_error, and nothing to distinguish it from a healthy standby until
	// the staleness watchdog eventually notices.
	ErrAllowlistRevisionDrift = errors.New(
		"canonical live scanner checkpoint adopted a different allowlist revision",
	)
	// ErrNoBlockAtPosition reports that a position PERMANENTLY holds no block,
	// and is the only way a Source may ask the scanner to advance past one.
	//
	// It exists for slot-based chains. Solana allocates a slot to a leader who
	// may fail to produce, so empty slots are routine and permanent, and the
	// next real block's PreviousBlockhash names its nearest NON-skipped
	// ancestor. Without this the scanner treats the gap as a read failure and
	// never advances: Solana ingestion halts on its first skipped slot, which in
	// practice is within minutes.
	//
	// A Source MUST NOT return this for a block it merely could not fetch — a
	// pruned range, a lagging replica, a transport error. Those are transient,
	// and mapping one to a permanent skip silently walks past real blocks and
	// loses every deposit in them. The distinction is the Source's to make
	// because only it can read the node's own answer: Solana's RPC, for
	// instance, distinguishes "slot skipped" from "block not available".
	ErrNoBlockAtPosition = errors.New("canonical live scanner position holds no block")

	ErrLeaseLost = errors.New("canonical live scanner lease was lost")
	ErrHalted    = errors.New("canonical live scanner is halted")
)

// Source is the node-only observation boundary. A chain's node client implements it.
// Every Block call must return complete receipts or fail without an envelope.
type Source[O any] interface {
	Heads(context.Context) (Heads, error)
	Header(context.Context, uint64) (BlockHeader, error)
	Block(context.Context, uint64) (BlockEnvelope[O], error)
}

// Decoder is immutable and pinned to the checkpoint's allowlist revision.
type Decoder[O any] interface {
	Decode(O) (DecodedTransaction, error)
}

// Writer is the transaction-bound canonical monetary writer. A production
// scanner receives *canonical.Writer; the interface also permits atomic fault
// injection in adversarial tests.
type Writer interface {
	WriteTx(context.Context, *gorm.DB, canonical.Batch) (canonical.Result, error)
	PersistConflict(context.Context, *canonical.ContentConflictError) error
}

// ReorgProjector reverses confirmed balance postings and emits their audit and
// notification evidence inside the scanner's reorg transaction.
type ReorgProjector interface {
	ReverseReorgTx(context.Context, *gorm.DB, uuid.UUID, time.Time) error
}

type Config struct {
	// Stream names the durable cursor a chain's live lane owns. Two chains must
	// never share one, so it is configuration rather than a package constant.
	Stream            string
	BlockchainID      uuid.UUID
	AllowlistRevision int64
	Owner             string
	Provider          string
	LeaseDuration     time.Duration
	CleanupTimeout    time.Duration
	MaxReorgDepth     uint64
	ReorgProjector    ReorgProjector
}

type Outcome string

const (
	OutcomeProvisioned Outcome = "provisioned"
	OutcomeNoWork      Outcome = "no_work"
	OutcomeBlock       Outcome = "block_committed"
	OutcomeSkipped     Outcome = "position_skipped"
	OutcomeRewound     Outcome = "reorg_rewound"
	OutcomeHalted      Outcome = "halted"
)

type Result struct {
	Outcome      Outcome
	Position     *int64
	NextPosition int64
	ReorgDepth   uint64
	Canonical    canonical.Result
}

// Scanner is safe to construct per replica. Concurrent replicas coordinate
// exclusively through the checkpoint lease and never share in-memory cursor
// state.
type Scanner[O any] struct {
	db      *gorm.DB
	source  Source[O]
	decoder Decoder[O]
	writer  Writer
	config  Config
}

func NewScanner[O any](db *gorm.DB, source Source[O], decoder Decoder[O], writer Writer, config Config) (*Scanner[O], error) {
	config.Owner = strings.TrimSpace(config.Owner)
	config.Provider = strings.TrimSpace(config.Provider)
	config.Stream = strings.TrimSpace(config.Stream)
	if config.CleanupTimeout == 0 && config.LeaseDuration > 0 {
		config.CleanupTimeout = config.LeaseDuration / 4
		if config.CleanupTimeout > maximumDefaultCleanupTimeout {
			config.CleanupTimeout = maximumDefaultCleanupTimeout
		}
	}
	if db == nil || source == nil || decoder == nil || writer == nil || config.BlockchainID == uuid.Nil ||
		config.Stream == "" || len(config.Stream) > 100 ||
		config.AllowlistRevision <= 0 || config.Owner == "" || len(config.Owner) > 255 ||
		config.Provider == "" || len(config.Provider) > 100 || config.LeaseDuration < time.Millisecond ||
		config.CleanupTimeout < time.Millisecond || config.CleanupTimeout >= config.LeaseDuration ||
		config.MaxReorgDepth == 0 {
		return nil, ErrInvalidConfiguration
	}
	return &Scanner[O]{db: db, source: source, decoder: decoder, writer: writer, config: config}, nil
}

// Provision establishes an authoritative anchor and the H/H+1 handoff. The
// strongest standard tag returned by the node is preferred so bootstrap does
// not unnecessarily anchor to a reorg-prone latest block.
func (s *Scanner[O]) Provision(ctx context.Context) (Result, error) {
	results, err := ProvisionAll(ctx, s)
	if err != nil {
		return Result{}, err
	}
	return results[0], nil
}

// RunOnce claims one delivery and either commits one contiguous block, rewinds
// one detected fork atomically, or only refreshes verified heads when caught
// up. All failure paths leave next_position unchanged.
func (s *Scanner[O]) RunOnce(ctx context.Context) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	lease, err := s.claim(ctx)
	if err != nil {
		return Result{}, err
	}
	if err := validateCheckpoint(lease); err != nil {
		return Result{}, s.fail(ctx, lease, "invalid_checkpoint", err)
	}

	heads, err := s.source.Heads(ctx)
	if err != nil {
		return Result{}, s.fail(ctx, lease, "read_heads_failed", err)
	}
	if err := validateHeads(heads); err != nil {
		return Result{}, s.halt(ctx, lease, heads, "invalid_node_heads", err)
	}
	observedPosition, err := persistentPosition(heads.Observed.Position)
	if err != nil {
		return Result{}, s.halt(ctx, lease, heads, "node_head_overflow", err)
	}
	lastPosition := lease.NextPosition - 1
	if observedPosition < lastPosition {
		return Result{}, s.fail(ctx, lease, "node_head_behind_checkpoint", errors.New("node observed head is behind the durable checkpoint"))
	}
	if observedPosition == lastPosition {
		if lease.LastBlockHash == nil || heads.Observed.Hash != *lease.LastBlockHash {
			return s.handleReorg(ctx, lease, heads, heads.Observed.Hash)
		}
		if err := s.finishNoWork(ctx, lease, heads); err != nil {
			return Result{}, err
		}
		return Result{Outcome: OutcomeNoWork, NextPosition: lease.NextPosition}, nil
	}

	position := lease.NextPosition
	envelope, err := s.source.Block(ctx, uint64(position))
	if errors.Is(err, ErrNoBlockAtPosition) {
		// Advance past a permanently empty position WITHOUT writing a block row
		// and WITHOUT touching last_block_hash.
		//
		// Both omissions are load bearing. Synthesising a block row would put an
		// on-chain identity that does not exist into chain_blocks, and the
		// parent-hash chain must keep pointing at the last REAL block, because
		// that is what the next real block's ParentHash names. Leaving the hash
		// alone preserves reorg detection exactly: a fork still shows up as a
		// ParentHash that does not match.
		return s.commitSkippedPosition(ctx, lease, heads, position)
	}
	if err != nil {
		return Result{}, s.fail(ctx, lease, "read_block_failed", err)
	}
	if envelope.Position != uint64(position) {
		return Result{}, s.halt(ctx, lease, heads, "node_block_position_mismatch", errors.New("node block position differs from checkpoint"))
	}
	if lease.LastBlockHash == nil || envelope.ParentHash != *lease.LastBlockHash {
		return s.handleReorg(ctx, lease, heads, envelope.ParentHash)
	}
	if uint64(position) == heads.Observed.Position && envelope.Hash != heads.Observed.Hash {
		// Heads and Block are two reads, and an RPC pool or a lagging tip
		// answers them a block apart routinely. The block is a good child of
		// the anchor (checked above), so this is a stale tip, not a fault:
		// release the lease and read again. A real fork shows in the parent
		// hash and takes the reorg path above.
		return Result{}, s.fail(ctx, lease, "node_head_hash_mismatch", errors.New("node block hash differs from observed head hash"))
	}

	blockID := uuid.New()
	transactions := make([]canonical.Transaction, 0, len(envelope.Observations))
	for index, observation := range envelope.Observations {
		if err := ctx.Err(); err != nil {
			return Result{}, s.fail(ctx, lease, "decode_cancelled", err)
		}
		decoded, decodeErr := s.decoder.Decode(observation)
		if decodeErr != nil {
			return Result{}, s.fail(ctx, lease, "decode_failed", fmt.Errorf("transaction %d: %w", index, decodeErr))
		}
		if len(decoded.Events) == 0 {
			continue
		}
		eventTime := envelope.BlockTime
		transaction, canonicalErr := CanonicalTransaction(
			decoded, &blockID, &eventTime, s.config.Provider+":block:"+envelope.Hash,
		)
		if canonicalErr != nil {
			return Result{}, s.fail(ctx, lease, "canonical_mapping_failed", canonicalErr)
		}
		transactions = append(transactions, transaction)
	}

	result, conflict, err := s.commitBlock(ctx, lease, heads, envelope, blockID, transactions)
	if conflict != nil {
		cleanupCtx, cancel := s.cleanupContext(ctx)
		defer cancel()
		persistErr := s.writer.PersistConflict(cleanupCtx, conflict)
		haltErr := s.haltWithContext(cleanupCtx, lease, heads, "canonical_content_conflict", conflict)
		if persistErr != nil {
			return Result{}, errors.Join(conflict, fmt.Errorf("persist canonical conflict: %w", persistErr), haltErr)
		}
		conflict.Persisted = true
		return Result{}, errors.Join(conflict, haltErr)
	}
	if err != nil {
		return Result{}, s.fail(ctx, lease, "commit_failed", err)
	}
	return result, nil
}

// claim takes the lease. The candidate is locked NO KEY UPDATE, the strength
// the UPDATE itself takes (no key column changes), so a confirmation decision
// in flight — which holds the row KEY SHARE — does not make the claim skip it
// as another replica's lease. A rewind or block commit still cannot overlap a
// decision: those go through lockLease's FOR UPDATE, which KEY SHARE refuses.
func (s *Scanner[O]) claim(ctx context.Context) (models.ChainSyncCheckpoint, error) {
	leaseMicros := s.config.LeaseDuration.Microseconds()
	var checkpoint models.ChainSyncCheckpoint
	result := s.db.WithContext(ctx).Raw(`
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET lease_owner = ?,
		       lease_acquired_at = CURRENT_TIMESTAMP,
		       lease_expires_at = CURRENT_TIMESTAMP + (? * INTERVAL '1 microsecond'),
		       updated_at = CURRENT_TIMESTAMP
		 WHERE checkpoint.id = (
		       SELECT candidate.id
		         FROM chain_sync_checkpoints AS candidate
		        WHERE candidate.blockchain_id = ?
		          AND candidate.stream = ?
		          AND candidate.allowlist_revision = ?
		          AND candidate.halted_at IS NULL
		          AND (
		              candidate.lease_owner IS NULL OR
		              candidate.lease_expires_at <= CURRENT_TIMESTAMP
		          )
		        FOR NO KEY UPDATE SKIP LOCKED
		        LIMIT 1
		 )
		RETURNING checkpoint.*
	`, s.config.Owner, leaseMicros, s.config.BlockchainID, s.config.Stream, s.config.AllowlistRevision).Scan(&checkpoint)
	if result.Error != nil {
		return models.ChainSyncCheckpoint{}, fmt.Errorf("claim EVM scanner checkpoint: %w", result.Error)
	}
	if result.RowsAffected == 1 {
		return checkpoint, nil
	}

	// The claim matched nothing. Work out why, because the reasons are not
	// equally benign and the predicate above cannot tell them apart.
	var state struct {
		Exists            bool
		HaltedAt          *time.Time
		AllowlistRevision int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT true AS exists, halted_at, allowlist_revision
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = ?
	`, s.config.BlockchainID, s.config.Stream).Scan(&state).Error; err != nil {
		return models.ChainSyncCheckpoint{}, fmt.Errorf("inspect EVM scanner checkpoint: %w", err)
	}
	if !state.Exists {
		return models.ChainSyncCheckpoint{}, ErrNotProvisioned
	}
	if state.HaltedAt != nil {
		return models.ChainSyncCheckpoint{}, ErrHalted
	}
	if state.AllowlistRevision != s.config.AllowlistRevision {
		return models.ChainSyncCheckpoint{}, fmt.Errorf(
			"%w: checkpoint is at revision %d, this scanner is pinned to %d",
			ErrAllowlistRevisionDrift, state.AllowlistRevision, s.config.AllowlistRevision)
	}
	return models.ChainSyncCheckpoint{}, ErrLeaseUnavailable
}

// commitSkippedPosition durably advances one position that holds no block.
//
// It writes nothing but the checkpoint. There is no canonical block, no
// transaction and no effect to record, because nothing happened at this
// position — the leader simply produced no block.
func (s *Scanner[O]) commitSkippedPosition(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	position int64,
) (Result, error) {
	// A skip is only representable once a real block anchors the chain. Carrying
	// "nothing" forward would write a zero UUID and an empty hash into the
	// checkpoint, destroying the very anchor the next block's ParentHash is
	// compared against — so this halts instead. Provisioning always establishes
	// a block first, which is why this is a corruption check rather than an
	// ordinary path.
	if lease.LastBlockID == nil || lease.LastBlockHash == nil {
		return Result{}, s.halt(ctx, lease, heads, "skip_without_anchor",
			errors.New("cannot skip a position before any block anchors the checkpoint"))
	}
	lag := int64(heads.Observed.Position) - position
	if lag < 0 {
		lag = 0
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease); err != nil {
			return err
		}
		// The previous block identity is carried forward unchanged. A skipped
		// position cannot be the parent of anything.
		lastBlockID := *lease.LastBlockID
		lastBlockHash := *lease.LastBlockHash
		return updateCheckpointSuccess(
			tx, lease, heads, position+1, lastBlockID, lastBlockHash, lag)
	})
	if err != nil {
		return Result{}, err
	}
	skipped := position
	return Result{
		Outcome: OutcomeSkipped, Position: &skipped, NextPosition: position + 1,
	}, nil
}

func (s *Scanner[O]) commitBlock(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	envelope BlockEnvelope[O],
	blockID uuid.UUID,
	transactions []canonical.Transaction,
) (Result, *canonical.ContentConflictError, error) {
	position, _ := persistentPosition(envelope.Position)
	finality := finalityAt(heads, envelope.Position)
	var writeResult canonical.Result
	var conflict *canonical.ContentConflictError
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease); err != nil {
			return err
		}
		block, err := ensureCanonicalBlock(tx, s.config.BlockchainID, s.config.Stream, envelope.Header(), finality, false)
		if err != nil {
			return err
		}
		if block.ID != blockID {
			for index := range transactions {
				transactions[index].Block.ID = &block.ID
			}
		}
		observationMeta, marshalErr := json.Marshal(map[string]any{
			"stream": s.config.Stream, "block_position": position, "block_hash": envelope.Hash,
		})
		if marshalErr != nil {
			return marshalErr
		}
		// Empty blocks still cross the runtime policy fence. Skipping the writer
		// here would let a mutable policy-head change advance the live checkpoint
		// until a monetary transaction happened to expose the drift.
		writeResult, err = s.writer.WriteTx(ctx, tx, canonical.Batch{
			BlockchainID: s.config.BlockchainID, AllowlistRevision: s.config.AllowlistRevision,
			Source: models.ChainEventSourceNode, Provider: s.config.Provider,
			Status: models.ChainEventStatusCanonical, Finality: finality,
			ObservedAt: heads.ObservedAt, ObservationMeta: observationMeta,
			Transactions: transactions,
		})
		if errors.As(err, &conflict) {
			return conflict
		}
		if err != nil {
			return err
		}
		next := position + 1
		lag := int64(heads.Observed.Position) - position
		return updateCheckpointSuccess(tx, lease, heads, next, block.ID, envelope.Hash, lag)
	})
	if conflict != nil {
		return Result{}, conflict, conflict
	}
	if err != nil {
		return Result{}, nil, err
	}
	return Result{Outcome: OutcomeBlock, Position: &position, NextPosition: position + 1, Canonical: writeResult}, nil, nil
}

func (s *Scanner[O]) handleReorg(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	nodeHashAtTip string,
) (Result, error) {
	// Rewind and monetary projection intentionally share one transaction, so a
	// projector failure rolls both back. Persist the network spend fence as soon
	// as the node/stored-anchor mismatch is observed: no balance or outbound
	// worker may keep trusting the old fork while ancestry is investigated. A
	// successful rewind clears this flag in updateCheckpointSuccess; every
	// failure path leaves it fail closed.
	if err := s.markReorgPending(ctx, lease); err != nil {
		return Result{}, s.fail(ctx, lease, "reorg_fence_failed", err)
	}
	ancestor, depth, haltReason, err := s.findCommonAncestor(ctx, lease, nodeHashAtTip)
	if err != nil {
		return Result{}, s.fail(ctx, lease, "read_reorg_ancestor_failed", err)
	}
	if haltReason != "" {
		return Result{Outcome: OutcomeHalted, NextPosition: lease.NextPosition}, s.halt(ctx, lease, heads, haltReason, errors.New(haltReason))
	}
	// A rewind either completes or fails: it cannot halt on its own. The only
	// halt reachable from here is the fatal one below, which the transaction
	// signals by error rather than by outcome.
	if err := s.rewind(ctx, lease, heads, ancestor, depth); err != nil {
		var fatal *fatalReorgError
		if errors.As(err, &fatal) {
			return Result{Outcome: OutcomeHalted, NextPosition: lease.NextPosition}, s.halt(ctx, lease, heads, fatal.reason, fatal)
		}
		return Result{}, s.fail(ctx, lease, "reorg_rewind_failed", err)
	}
	return Result{Outcome: OutcomeRewound, Position: &ancestor.Position, NextPosition: ancestor.Position + 1, ReorgDepth: depth}, nil
}

func (s *Scanner[O]) markReorgPending(ctx context.Context, lease models.ChainSyncCheckpoint) error {
	fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ReorgFenceWaitTimeout)
	defer cancel()
	result := s.db.WithContext(fenceCtx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET scanner_stale = true, scanner_lag = NULL,
		       last_error = 'reorg_projection_pending', updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND version = ? AND next_position = ?
		   AND last_block_id IS NOT DISTINCT FROM ?
		   AND last_block_hash IS NOT DISTINCT FROM ?
		   AND allowlist_revision = ? AND halted_at IS NULL
	`, lease.ID, lease.Version, lease.NextPosition, lease.LastBlockID,
		lease.LastBlockHash, lease.AllowlistRevision)
	if result.Error != nil {
		return fmt.Errorf("persist EVM reorg spend fence: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

type blockAnchor struct {
	ID         uuid.UUID
	Position   int64
	BlockHash  string
	ParentHash *string
}

// findCommonAncestor walks back through STORED CANONICAL BLOCKS, not through
// positions.
//
// # Why the distinction is load-bearing
//
// It used to step `tip - depth` and halt with canonical_chain_gap the moment no
// canonical block sat at that exact number. That is correct on a chain whose
// positions are contiguous and WRONG on one that skips them. Solana skips slots
// constantly — a leader that produces nothing simply leaves its slot empty — so
// the very first reorg would step onto an empty slot and halt the scanner
// permanently, on an entirely healthy chain.
//
// Walking "the greatest canonical position below this one" is identical to
// `-1` where positions are contiguous, so EVM and Bitcoin are unaffected, and it
// is the only formulation that is right on both.
//
// The returned depth therefore counts BLOCKS WALKED, not the position delta.
// rewind relies on that: it compares the count against the blocks it locks.
func (s *Scanner[O]) findCommonAncestor(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	nodeHashAtTip string,
) (blockAnchor, uint64, string, error) {
	// The tip is a bound, not an assertion that a block sits there: on a
	// skipping chain the checkpoint may have advanced past empty slots.
	position := lease.NextPosition - 1
	for depth := uint64(0); depth <= s.config.MaxReorgDepth; depth++ {
		if err := ctx.Err(); err != nil {
			return blockAnchor{}, depth, "", err
		}
		var stored blockAnchor
		// At depth 0 the tip position itself is admissible; below that the walk
		// must strictly descend or it would revisit the same block forever.
		comparison := "<="
		if depth > 0 {
			comparison = "<"
		}
		result := s.db.WithContext(ctx).Raw(`
			SELECT id, position, block_hash, parent_hash
			  FROM chain_blocks
			 WHERE blockchain_id = ? AND position `+comparison+` ? AND status = 'canonical'
			 ORDER BY position DESC
			 LIMIT 1
		`, s.config.BlockchainID, position).Scan(&stored)
		if result.Error != nil {
			return blockAnchor{}, depth, "", result.Error
		}
		if result.RowsAffected != 1 || stored.ID == uuid.Nil || stored.BlockHash == "" {
			// Nothing canonical at or below here. At depth 0 the checkpoint
			// points into empty space; deeper, the walk ran off the oldest block
			// this deployment has ever stored without finding agreement.
			if depth == 0 {
				return blockAnchor{}, depth, "canonical_chain_gap", nil
			}
			return blockAnchor{}, depth, "reorg_genesis_mismatch", nil
		}
		if depth == 0 && (lease.LastBlockID == nil || *lease.LastBlockID != stored.ID ||
			lease.LastBlockHash == nil || *lease.LastBlockHash != stored.BlockHash) {
			return blockAnchor{}, depth, "checkpoint_anchor_mismatch", nil
		}
		position = stored.Position

		nodeHash := nodeHashAtTip
		if depth != 0 {
			// Asked at the position a block IS stored at, which is why the walk
			// had to find it rather than compute it: a skipped slot has no
			// header to read and the node would answer with nothing.
			header, err := s.source.Header(ctx, uint64(stored.Position))
			if errors.Is(err, ErrNoBlockAtPosition) {
				// The node has no block where one was stored — at `confirmed`
				// commitment a Solana slot can lose its block. That is the node
				// disagreeing with the stored block, not a read failure: keep
				// descending, as the forward path skips such a slot.
				continue
			}
			if err != nil {
				return blockAnchor{}, depth, "", fmt.Errorf(
					"read reorg candidate %d: %w", stored.Position, err)
			}
			nodeHash = header.Hash
		}
		if nodeHash == stored.BlockHash {
			return stored, depth, "", nil
		}
	}
	return blockAnchor{}, s.config.MaxReorgDepth, "reorg_depth_exceeded", nil
}

func (s *Scanner[O]) rewind(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	ancestor blockAnchor,
	depth uint64,
) error {
	confirmedReverted := int64(0)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease); err != nil {
			return err
		}
		var lockedAncestor models.ChainBlock
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND blockchain_id = ? AND status = ?", ancestor.ID, s.config.BlockchainID, models.ChainBlockStatusCanonical).
			First(&lockedAncestor).Error; err != nil {
			return &fatalReorgError{reason: "common_ancestor_changed", err: err}
		}
		if lockedAncestor.Position != ancestor.Position || lockedAncestor.BlockHash == nil || *lockedAncestor.BlockHash != ancestor.BlockHash {
			return &fatalReorgError{reason: "common_ancestor_changed"}
		}

		var blocks []models.ChainBlock
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("blockchain_id = ? AND position > ? AND position < ? AND status = ?", s.config.BlockchainID, ancestor.Position, lease.NextPosition, models.ChainBlockStatusCanonical).
			Order("position DESC").Find(&blocks).Error; err != nil {
			return err
		}
		if len(blocks) != int(depth) {
			return &fatalReorgError{reason: "canonical_reorg_range_changed"}
		}
		// Continuity is checked through PARENT HASHES, not through positions.
		//
		// The position arithmetic that used to be here — expecting each block at
		// ancestor.Position + n — encodes the same contiguity assumption
		// findCommonAncestor had, and breaks on the same chains: a skipped Solana
		// slot makes a perfectly linked range look discontinuous and turns a
		// routine rewind into a fatal halt.
		//
		// The parent-hash chain is the stronger check anyway. Positions can agree
		// while ancestry does not; ancestry cannot agree while the chain is
		// broken, which is the property the rewind actually depends on.
		olderHash := ancestor.BlockHash
		olderPosition := ancestor.Position
		for index := len(blocks) - 1; index >= 0; index-- {
			block := blocks[index]
			if block.BlockHash == nil || block.ParentHash == nil ||
				*block.ParentHash != olderHash || block.Position <= olderPosition {
				return &fatalReorgError{reason: "canonical_reorg_range_discontinuous"}
			}
			olderHash = *block.BlockHash
			olderPosition = block.Position
		}
		ids := make([]uuid.UUID, 0, len(blocks))
		for _, block := range blocks {
			ids = append(ids, block.ID)
		}
		if len(ids) == 0 {
			return &fatalReorgError{reason: "empty_reorg_range"}
		}

		matchTransactions := tx.Model(&models.ChainTransaction{}).
			Where("blockchain_id = ?", s.config.BlockchainID).
			Where(`
				inclusion_block_id IN ? OR EXISTS (
					SELECT 1 FROM chain_blocks AS old_block
					 WHERE old_block.id IN ?
					   AND old_block.blockchain_id = chain_transactions.blockchain_id
					   AND old_block.position = chain_transactions.inclusion_position
					   AND old_block.block_hash = chain_transactions.inclusion_block_hash
				)
			`, ids, ids)
		var affectedTransactions []struct {
			ID    uuid.UUID
			State models.ChainTransactionState
		}
		if err := matchTransactions.Select("id, state").Order("id").Scan(&affectedTransactions).Error; err != nil {
			return err
		}
		confirmedTransactions := make([]uuid.UUID, 0, len(affectedTransactions))
		affectedTransactionIDs := make([]uuid.UUID, 0, len(affectedTransactions))
		for _, transaction := range affectedTransactions {
			affectedTransactionIDs = append(affectedTransactionIDs, transaction.ID)
			if transaction.State == models.ChainTransactionStateConfirmed {
				confirmedTransactions = append(confirmedTransactions, transaction.ID)
			}
		}
		confirmedReverted = int64(len(confirmedTransactions))
		if confirmedReverted != 0 && s.config.ReorgProjector == nil {
			return &fatalReorgError{reason: "confirmed_reorg_projector_unavailable"}
		}
		var reorgTime time.Time
		if err := tx.Raw("SELECT CURRENT_TIMESTAMP").Scan(&reorgTime).Error; err != nil || reorgTime.IsZero() {
			return fmt.Errorf("read reorg database time: %w", err)
		}
		transactionUpdate := tx.Model(&models.ChainTransaction{}).
			Where("blockchain_id = ? AND id IN ?", s.config.BlockchainID, affectedTransactionIDs).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count":   gorm.Expr("CASE WHEN confirmation_mode = 'count' THEN 0 ELSE NULL END"),
				"remaining_confirmation_count": gorm.Expr("CASE WHEN confirmation_mode = 'count' THEN required_confirmation_count ELSE NULL END"),
				"progress_percent":             gorm.Expr("CASE WHEN confirmation_mode = 'count' THEN 0 ELSE NULL END"),
				"required_position":            nil, "processed_position": nil,
				"current_phase": gorm.Expr(`CASE
				WHEN confirmation_mode IN ('safe_tag', 'finalized_tag') THEN 'pending'
				WHEN confirmation_mode = 'commitment' THEN 'pending'
				WHEN confirmation_mode = 'validated' THEN 'pending_validation'
				ELSE NULL END`),
				"confirmation_calculated_at": reorgTime,
				"scanner_stale":              true, "scanner_lag": nil,
				"reverted_at": reorgTime, "updated_at": reorgTime,
			})
		if transactionUpdate.Error != nil {
			return fmt.Errorf("revert EVM chain transactions: %w", transactionUpdate.Error)
		}
		if transactionUpdate.RowsAffected != int64(len(affectedTransactionIDs)) {
			return errors.New("EVM reorg transaction set changed while locked")
		}
		// The projector also owns outbound reorg fencing. A withdrawal may be
		// linked while its transaction is only detected/confirming, so limiting
		// projection to confirmed transactions would strand its durable holds and
		// repeatedly feed reverted evidence to the settlement worker. Production
		// always configures the projector; nil remains supported for scanner tests
		// that do not cross a confirmed accounting boundary.
		if s.config.ReorgProjector != nil {
			for _, transactionID := range affectedTransactionIDs {
				if err := s.config.ReorgProjector.ReverseReorgTx(ctx, tx, transactionID, reorgTime); err != nil {
					return &fatalReorgError{
						reason: "reorg_projection_failed",
						err:    fmt.Errorf("project reverted EVM transaction %s: %w", transactionID, err),
					}
				}
			}
		}

		if err := tx.Model(&models.ChainEvent{}).
			Where("blockchain_id = ?", s.config.BlockchainID).
			Where(`
				block_id IN ? OR EXISTS (
					SELECT 1 FROM chain_blocks AS old_block
					 WHERE old_block.id IN ?
					   AND old_block.blockchain_id = chain_events.blockchain_id
					   AND old_block.position = chain_events.block_position
					   AND old_block.block_hash = chain_events.block_hash
				)
			`, ids, ids).
			Updates(map[string]any{
				"status":     models.ChainEventStatusOrphaned,
				"finality":   models.ChainFinalityProvisional,
				"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
			}).Error; err != nil {
			return fmt.Errorf("orphan EVM chain events: %w", err)
		}
		for _, block := range blocks {
			if err := tx.Model(&models.ChainBlock{}).Where("id = ? AND status = ?", block.ID, models.ChainBlockStatusCanonical).
				Updates(map[string]any{
					"status":     models.ChainBlockStatusOrphaned,
					"finality":   models.ChainFinalityProvisional,
					"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
				}).Error; err != nil {
				return fmt.Errorf("orphan EVM block %d: %w", block.Position, err)
			}
		}

		lag := int64(heads.Observed.Position) - ancestor.Position
		return updateCheckpointSuccess(tx, lease, heads, ancestor.Position+1, ancestor.ID, ancestor.BlockHash, lag)
	})
}

func (s *Scanner[O]) finishNoWork(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease); err != nil {
			return err
		}
		return updateCheckpointSuccess(tx, lease, heads, lease.NextPosition, *lease.LastBlockID, *lease.LastBlockHash, 0)
	})
}

func (s *Scanner[O]) fail(ctx context.Context, lease models.ChainSyncCheckpoint, code string, cause error) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	result := s.db.WithContext(cleanupCtx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       scanner_stale = true, last_error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP
	`, code, lease.ID, s.config.Owner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return errors.Join(cause, fmt.Errorf("persist EVM scanner failure: %w", result.Error))
	}
	if result.RowsAffected != 1 {
		return errors.Join(cause, ErrLeaseLost)
	}
	return fmt.Errorf("%s: %w", code, cause)
}

func (s *Scanner[O]) halt(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads, reason string, cause error) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	return s.haltWithContext(cleanupCtx, lease, heads, reason, cause)
}

func (s *Scanner[O]) haltWithContext(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads, reason string, cause error) error {
	headErr := validateHeads(heads)
	var observedPosition int64
	var safePosition, finalizedPosition *int64
	if headErr == nil {
		observedPosition, safePosition, finalizedPosition, headErr = headPositions(heads)
	}
	if headErr != nil {
		observedPosition, safePosition, finalizedPosition = 0, nil, nil
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       observed_position = CASE WHEN ? THEN observed_position ELSE ? END,
		       observed_hash = CASE WHEN ? THEN observed_hash ELSE ? END,
		       safe_position = CASE WHEN ? THEN safe_position ELSE ? END,
		       safe_hash = CASE WHEN ? THEN safe_hash ELSE ? END,
		       finalized_position = CASE WHEN ? THEN finalized_position ELSE ? END,
		       finalized_hash = CASE WHEN ? THEN finalized_hash ELSE ? END,
		       node_heads_observed_at = CASE WHEN ? THEN node_heads_observed_at ELSE CURRENT_TIMESTAMP END,
		       scanner_stale = true, scanner_lag = NULL,
		       halted_at = CURRENT_TIMESTAMP, halt_reason = ?, last_error = ?,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP
	`, headErr != nil, observedPosition, headErr != nil, heads.Observed.Hash,
		headErr != nil, safePosition, headErr != nil, headHash(heads.Safe),
		headErr != nil, finalizedPosition, headErr != nil, headHash(heads.Finalized),
		headErr != nil, reason, reason, lease.ID, s.config.Owner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return errors.Join(cause, fmt.Errorf("persist EVM scanner halt: %w", result.Error))
	}
	if result.RowsAffected != 1 {
		return errors.Join(cause, ErrLeaseLost)
	}
	return fmt.Errorf("%w: %s: %v", ErrHalted, reason, cause)
}

func (s *Scanner[O]) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.config.CleanupTimeout)
}

func lockLease(tx *gorm.DB, lease models.ChainSyncCheckpoint) error {
	var locked struct{ ID uuid.UUID }
	result := tx.Raw(`
		SELECT id
		  FROM chain_sync_checkpoints
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP AND halted_at IS NULL
		 FOR UPDATE
	`, lease.ID, lease.LeaseOwner, lease.LeaseAcquiredAt).Scan(&locked)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 || locked.ID != lease.ID {
		return ErrLeaseLost
	}
	return nil
}

func updateCheckpointSuccess(
	tx *gorm.DB,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	nextPosition int64,
	lastBlockID uuid.UUID,
	lastBlockHash string,
	lag int64,
) error {
	observedPosition, safePosition, finalizedPosition, err := headPositions(heads)
	if err != nil {
		return err
	}
	if lag < 0 {
		return errors.New("negative scanner lag")
	}
	result := tx.Exec(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?, version = version + 1,
		       observed_position = ?, observed_hash = ?, safe_position = ?, safe_hash = ?,
		       finalized_position = ?, finalized_hash = ?, node_heads_observed_at = CURRENT_TIMESTAMP,
		       last_successful_scan_at = CURRENT_TIMESTAMP, scanner_stale = false, scanner_lag = ?,
		       -- A successful advance is by definition not halted, so these are
		       -- cleared rather than parameterised. Halting is s.halt's job.
		       halted_at = NULL, halt_reason = NULL, last_error = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP
	`, nextPosition, lastBlockID, lastBlockHash,
		observedPosition, heads.Observed.Hash, safePosition, headHash(heads.Safe),
		finalizedPosition, headHash(heads.Finalized), lag,
		lease.ID, lease.LeaseOwner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

func ensureCanonicalBlock(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	stream string,
	anchor BlockHeader,
	finality models.ChainFinality,
	bootstrap bool,
) (models.ChainBlock, error) {
	position, err := persistentPosition(anchor.Position)
	if err != nil {
		return models.ChainBlock{}, err
	}
	var incumbent models.ChainBlock
	load := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("blockchain_id = ? AND position = ? AND block_hash = ?", blockchainID, position, anchor.Hash).
		First(&incumbent)
	if load.Error == nil {
		if incumbent.ParentHash == nil || *incumbent.ParentHash != anchor.ParentHash ||
			(incumbent.BlockTime != nil && !incumbent.BlockTime.UTC().Equal(anchor.BlockTime.UTC())) {
			return models.ChainBlock{}, errors.New("persisted block identity differs from node envelope")
		}
		if incumbent.Status != models.ChainBlockStatusCanonical || incumbent.Finality != finality {
			if err := tx.Model(&models.ChainBlock{}).Where("id = ?", incumbent.ID).Updates(map[string]any{
				"status": models.ChainBlockStatusCanonical, "finality": finality,
				"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
			}).Error; err != nil {
				return models.ChainBlock{}, err
			}
			incumbent.Status, incumbent.Finality = models.ChainBlockStatusCanonical, finality
		}
		return incumbent, nil
	}
	if !errors.Is(load.Error, gorm.ErrRecordNotFound) {
		return models.ChainBlock{}, load.Error
	}
	metadata := datatypes.JSON([]byte(`{"stream":"` + stream + `"}`))
	if bootstrap {
		metadata = datatypes.JSON([]byte(`{"bootstrap_anchor":true,"stream":"` + stream + `"}`))
	}
	hash, parent, blockTime := anchor.Hash, anchor.ParentHash, anchor.BlockTime.UTC()
	record := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, ParentHash: &parent, BlockTime: &blockTime,
		Status: models.ChainBlockStatusCanonical, Finality: finality, Metadata: metadata,
	}
	if err := tx.Omit(clause.Associations).Create(&record).Error; err != nil {
		return models.ChainBlock{}, fmt.Errorf("insert canonical block %d: %w", position, err)
	}
	return record, nil
}

func validateCheckpoint(checkpoint models.ChainSyncCheckpoint) error {
	if checkpoint.ID == uuid.Nil || checkpoint.NextPosition <= 0 || checkpoint.LastBlockID == nil ||
		*checkpoint.LastBlockID == uuid.Nil || checkpoint.LastBlockHash == nil || strings.TrimSpace(*checkpoint.LastBlockHash) == "" ||
		checkpoint.LeaseOwner == nil || checkpoint.LeaseAcquiredAt == nil || checkpoint.LeaseExpiresAt == nil {
		return errors.New("incomplete EVM checkpoint anchor or lease")
	}
	return nil
}

func validateHeads(heads Heads) error {
	if strings.TrimSpace(heads.Observed.Hash) == "" {
		return errors.New("EVM observed head hash is required")
	}
	if _, err := persistentPosition(heads.Observed.Position); err != nil {
		return err
	}
	if heads.Safe != nil {
		if strings.TrimSpace(heads.Safe.Hash) == "" || heads.Safe.Position > heads.Observed.Position {
			return errors.New("invalid EVM safe head")
		}
		if _, err := persistentPosition(heads.Safe.Position); err != nil {
			return err
		}
	}
	if heads.Finalized != nil {
		limit := heads.Observed.Position
		if heads.Safe != nil {
			limit = heads.Safe.Position
		}
		if strings.TrimSpace(heads.Finalized.Hash) == "" || heads.Finalized.Position > limit {
			return errors.New("invalid EVM finalized head")
		}
		if _, err := persistentPosition(heads.Finalized.Position); err != nil {
			return err
		}
	}
	return nil
}

func headPositions(heads Heads) (int64, *int64, *int64, error) {
	observed, err := persistentPosition(heads.Observed.Position)
	if err != nil {
		return 0, nil, nil, err
	}
	var safe, finalized *int64
	if heads.Safe != nil {
		position, err := persistentPosition(heads.Safe.Position)
		if err != nil {
			return 0, nil, nil, err
		}
		safe = &position
	}
	if heads.Finalized != nil {
		position, err := persistentPosition(heads.Finalized.Position)
		if err != nil {
			return 0, nil, nil, err
		}
		finalized = &position
	}
	return observed, safe, finalized, nil
}

func persistentPosition(position uint64) (int64, error) {
	if position > math.MaxInt64 {
		return 0, errors.New("EVM position exceeds persistence range")
	}
	return int64(position), nil
}

func finalityAt(heads Heads, position uint64) models.ChainFinality {
	if heads.Finalized != nil && position <= heads.Finalized.Position {
		return models.ChainFinalityFinalized
	}
	if heads.Safe != nil && position <= heads.Safe.Position {
		return models.ChainFinalityConfirmed
	}
	return models.ChainFinalityProvisional
}

func headHash(head *Head) *string {
	if head == nil {
		return nil
	}
	return cloneString(&head.Hash)
}

type fatalReorgError struct {
	reason string
	err    error
}

func (e *fatalReorgError) Error() string {
	if e.err == nil {
		return e.reason
	}
	return e.reason + ": " + e.err.Error()
}

func (e *fatalReorgError) Unwrap() error { return e.err }
