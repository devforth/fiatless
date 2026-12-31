package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maximumDefaultCleanupTimeout = 5 * time.Second

// A block's write, or a rewind, gets this per row it writes or orphans when that passes the configured lease, so the
// densest block a network's gas limit allows commits on any network.
const rowWriteBudget = time.Millisecond

// A rewind takes back each transaction in 7 to 12 statements of its own: this per transaction covers them on a
// database about a millisecond away.
const reversalWriteBudget = 15 * time.Millisecond

// Each write or rewind in a row its lease cut doubles the next one's, up to this, so any slow database is passed.
const maximumGrownLease = 30 * time.Minute

const MaximumHeadsReuse = time.Second

// The longest a reorg's fence waits for the writes that hold the checkpoint shared.
const ReorgFenceWaitTimeout = 3 * time.Minute

var (
	ErrInvalidConfiguration = errors.New("invalid canonical live scanner configuration")
	ErrNotProvisioned       = errors.New("canonical live scanner checkpoint is not provisioned")
	ErrLeaseUnavailable     = errors.New("canonical live scanner lease is unavailable")
	// The decoder is stale and could not follow; unlike ErrLeaseUnavailable, not benign contention.
	ErrAllowlistRevisionDrift = errors.New(
		"canonical live scanner checkpoint adopted a different allowlist revision",
	)
	// Only for a position that permanently holds no block (an empty Solana slot). Never for a
	// fetch failure: a skip silently loses every deposit in the block.
	ErrNoBlockAtPosition = errors.New("canonical live scanner position holds no block")

	ErrLeaseLost = errors.New("canonical live scanner lease was lost")
	ErrHalted    = errors.New("canonical live scanner is halted")
	// The block was read; its write outlasted the lease renewed for it, so the database, not the node, was slow.
	ErrWriteInterrupted = errors.New("canonical live scanner block write outlasted its lease")
)

// A block read the node refuses for a lasting reason an operator must act on; the scanner records
// Reason where it would record read_block_failed, and retries the same block.
type ReadFailure struct {
	Reason string
	Err    error
}

func (f *ReadFailure) Error() string { return f.Err.Error() }

func (f *ReadFailure) Unwrap() error { return f.Err }

func readFailureCode(err error) string {
	var named *ReadFailure
	if errors.As(err, &named) && named.Reason != "" {
		return named.Reason
	}
	return "read_block_failed"
}

// Block hands each observation to visit as it is read, then returns the header; it never holds the
// whole block. A failed read may have visited part of it, so callers keep nothing on error. visit's
// error ends the read, and errors.Is finds it in what Block returns.
type Source[O any] interface {
	Heads(context.Context) (Heads, error)
	Header(context.Context, uint64) (BlockHeader, error)
	Block(ctx context.Context, position uint64, visit func(O) error) (BlockHeader, error)
}

// Immutable and pinned to one revision; adoption swaps the whole decoder.
type Decoder[O any] interface {
	Decode(O) (DecodedTransaction, error)
}

// Must return a decoder for exactly that revision, or an error; the scanner retries next tick.
type Reloader[O any] func(ctx context.Context, revision int64) (Decoder[O], error)

type Writer interface {
	WriteTx(context.Context, *gorm.DB, canonical.Batch) (canonical.Result, error)
}

type ReorgProjector interface {
	ReverseReorgTx(context.Context, *gorm.DB, uuid.UUID, time.Time) error
}

type Config struct {
	// Two chains must never share a stream.
	Stream            string
	BlockchainID      uuid.UUID
	AllowlistRevision int64
	Owner             string
	Provider          string
	LeaseDuration     time.Duration
	CleanupTimeout    time.Duration
	MaxReorgDepth     uint64
	ReorgProjector    ReorgProjector
	// Must equal the writer's mode: EVM stores EIP-55 and decodes lowercase; base58/bech32 never fold.
	AddressMode canonical.AddressMode
	// A step below the last observed head may reuse those heads this long; zero reads the node every step.
	HeadsReuse time.Duration
	// Blocks read and decoded ahead of the next step; zero reads each block in its own step.
	PrefetchDepth int
	// A block's read may outlast the run, as its write does, inside the lease its step claimed: a block as
	// large as the protocol allows is then read. EVM leaves it off, to name a node slower than its run.
	ReadWithinLease bool
	// The family's check of a block against its parent's stored metadata; its error fails the step, the block unread.
	FollowsParent func(parent json.RawMessage, child BlockHeader) error
	// Takes the family's own cursors back to the first replaced position, in the rewind's transaction; nil has none.
	Rewound func(tx *gorm.DB, first int64) error
	// Transactions plus effects a step's own read keeps, zero for any; past it the read fails as ForegroundRefusal.
	ForegroundBudget  int
	ForegroundRefusal string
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

// Replicas coordinate only through the checkpoint lease, never in-memory state.
type Scanner[O any] struct {
	db     *gorm.DB
	source Source[O]
	writer Writer
	config Config

	// Guards decoder and revision together; adoption happens only inside claim, so a tick never
	// straddles two revisions.
	mu       sync.RWMutex
	decoder  Decoder[O]
	revision int64
	reload   Reloader[O]

	headsMu sync.Mutex
	heads   Heads
	headsAt time.Time

	prefetch *prefetcher

	// Writes and rewinds in a row their lease cut; this replica's next lease grows with it (writeLease).
	cuts atomic.Int32

	// How far this replica's walk back over a reorg got, so a run its deadline cut goes on in the next: the last stored
	// block that differed, for this stored tip and this node hash at it. A hash fixes the whole branch below it.
	walk reorgWalk
}

type reorgWalk struct {
	tip      uuid.UUID
	node     string
	position int64
	depth    uint64
}

func NewScanner[O any](db *gorm.DB, source Source[O], decoder Decoder[O], writer Writer, config Config) (*Scanner[O], error) {
	config.Owner = strings.TrimSpace(config.Owner)
	config.Provider = strings.TrimSpace(config.Provider)
	config.Stream = strings.TrimSpace(config.Stream)
	if config.CleanupTimeout == 0 && config.LeaseDuration > 0 {
		config.CleanupTimeout = min(config.LeaseDuration/4, maximumDefaultCleanupTimeout)
	}
	if db == nil || source == nil || decoder == nil || writer == nil || config.BlockchainID == uuid.Nil ||
		config.Stream == "" || len(config.Stream) > 100 ||
		config.AllowlistRevision <= 0 || config.Owner == "" || len(config.Owner) > 255 ||
		config.Provider == "" || len(config.Provider) > 100 || config.LeaseDuration < time.Millisecond ||
		config.CleanupTimeout < time.Millisecond || config.CleanupTimeout >= config.LeaseDuration ||
		config.MaxReorgDepth == 0 || config.MaxReorgDepth > math.MaxInt64 ||
		config.HeadsReuse < 0 || config.HeadsReuse > MaximumHeadsReuse ||
		config.PrefetchDepth < 0 || config.PrefetchDepth > MaximumPrefetchDepth ||
		(config.AddressMode != canonical.AddressExact && config.AddressMode != canonical.AddressCaseInsensitive) {
		return nil, ErrInvalidConfiguration
	}
	scanner := &Scanner[O]{
		db: db, source: source, writer: writer, config: config,
		decoder: decoder, revision: config.AllowlistRevision,
	}
	if config.PrefetchDepth > 0 {
		scanner.prefetch = newPrefetcher(scanner.decodeBlock, config.PrefetchDepth)
	}
	return scanner, nil
}

// Under ReadWithinLease the rest of the step may run until the lease claimed at claimed ends, short of
// cleanup; a shutdown still stops it, and a run that ends later keeps its own deadline.
func (s *Scanner[O]) readContext(ctx context.Context, claimed time.Time) (context.Context, context.CancelFunc) {
	bound := claimed.Add(s.config.LeaseDuration - s.config.CleanupTimeout)
	if deadline, limited := ctx.Deadline(); !s.config.ReadWithinLease || !limited || !deadline.Before(bound) {
		return ctx, func() {}
	}
	return tasks.Lift(ctx, bound)
}

func (s *Scanner[O]) readBlock(ctx context.Context, position uint64, heads Heads) (decodedBlock, error) {
	if s.prefetch == nil {
		return s.decodeBlock(ctx, position, 0)
	}
	s.prefetch.setHead(heads.Observed.Position)
	return s.prefetch.get(ctx, position, s.Revision())
}

// Decodes each observation as the source reads it and keeps what carries events; past budget it stops. Zero is a
// step's own read, under the foreground budget. A refused transaction stops the decoding, not the read.
func (s *Scanner[O]) decodeBlock(ctx context.Context, position uint64, budget int) (decodedBlock, error) {
	// A prefetch keeps no more than the step would, so a block past the family's budget is refused on either path.
	foreground := budget == 0
	if limit := s.config.ForegroundBudget; foreground || limit > 0 && limit < budget {
		budget = limit
	}
	s.mu.RLock()
	decoder, revision := s.decoder, s.revision
	s.mu.RUnlock()
	block := decodedBlock{revision: revision}
	index, weight := 0, 0
	header, err := s.source.Block(ctx, position, func(observation O) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		index++
		if block.decodeErr != nil {
			return nil
		}
		decoded, err := decoder.Decode(observation)
		if err != nil {
			block.decodeErr = fmt.Errorf("transaction %d: %w", index-1, err)
			return nil
		}
		if len(decoded.Events) == 0 {
			return nil
		}
		weight++
		for _, event := range decoded.Events {
			weight += len(event.Effects)
		}
		if budget > 0 && weight > budget {
			if foreground {
				return &ReadFailure{Reason: s.config.ForegroundRefusal, Err: fmt.Errorf("block %d holds more than %d "+
					"transactions and effects, more than any valid block of its network does, so its node or a proxy in "+
					"front of it is broken; the scanner reads the block again every cycle and never skips it "+
					"(https://fiatless.devforth.io/operate/alerts/scanners#scannerbehindhead)", position, budget)}
			}
			return errOverPrefetchBudget
		}
		block.transactions = append(block.transactions, decoded)
		return nil
	})
	if err != nil {
		// A failed or abandoned read keeps nothing: a prefetch holds its result until a step asks.
		return decodedBlock{}, err
	}
	block.header = header
	return block, nil
}

// Without a reloader, revision drift fails every tick until a restart.
func (s *Scanner[O]) SetReloader(reload Reloader[O]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload = reload
}

func (s *Scanner[O]) Revision() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

func (s *Scanner[O]) currentDecoder() Decoder[O] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.decoder
}

func (s *Scanner[O]) adopt(ctx context.Context, revision int64) error {
	s.mu.RLock()
	reload, pinned := s.reload, s.revision
	s.mu.RUnlock()
	if reload == nil {
		return errors.New("no reloader is set")
	}
	decoder, err := reload(ctx, revision)
	if err != nil {
		return err
	}
	if decoder == nil {
		return errors.New("reloader returned no decoder")
	}
	s.mu.Lock()
	s.decoder, s.revision = decoder, revision
	s.mu.Unlock()
	applog.L().Info("canonical scanner adopted allowlist revision",
		"stream", s.config.Stream, "blockchain_id", s.config.BlockchainID,
		"from_revision", pinned, "revision", revision)
	return nil
}

// Anchors at the strongest tag the node offers, not needlessly at the reorg-prone latest block.
func (s *Scanner[O]) Provision(ctx context.Context) (Result, error) {
	results, err := ProvisionAll(ctx, s)
	if err != nil {
		return Result{}, err
	}
	return results[0], nil
}

// Every failure path leaves next_position unchanged.
func (s *Scanner[O]) RunOnce(ctx context.Context) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	claimed := time.Now()
	lease, err := s.claim(ctx)
	if err != nil {
		return Result{}, err
	}
	if err := validateCheckpoint(lease); err != nil {
		return Result{}, s.fail(ctx, lease, Heads{}, "invalid_checkpoint", err)
	}

	heads, err := s.stepHeads(ctx, lease.NextPosition)
	if err != nil {
		return Result{}, s.fail(ctx, lease, Heads{}, "read_heads_failed", err)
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
		lost, err := s.nodeLostTheChain(ctx, lastPosition, heads.Observed)
		if err != nil {
			return Result{}, s.fail(ctx, lease, heads, "node_head_behind_checkpoint", err)
		}
		if lost {
			return Result{}, s.halt(ctx, lease, heads, NodeHeadBelowCheckpoint, fmt.Errorf("the node's head %d is more "+
				"than the %d-block rewind below block %d this network committed, and it is not the block committed "+
				"there: the node holds another chain, such as a testnet that restarted, or has lost this one",
				heads.Observed.Position, s.config.MaxReorgDepth, lastPosition))
		}
		return Result{}, s.fail(ctx, lease, heads, "node_head_behind_checkpoint", errors.New("node observed head is behind the durable checkpoint"))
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
	ctx, cancelRead := s.readContext(ctx, claimed)
	defer cancelRead()
	block, err := s.readBlock(ctx, uint64(position), heads) //nolint:gosec // G115: validateCheckpoint held it above 0
	if errors.Is(err, ErrNoBlockAtPosition) {
		// No block row and last_block_hash untouched: the next real block's parent is the last real block.
		return s.commitSkippedPosition(ctx, lease, heads, position)
	}
	if err != nil {
		return Result{}, s.fail(ctx, lease, heads, readFailureCode(err), err)
	}
	header := block.header
	if header.Position != uint64(position) { //nolint:gosec // G115: validateCheckpoint held it above 0
		return Result{}, s.halt(ctx, lease, heads, "node_block_position_mismatch", errors.New("node block position differs from checkpoint"))
	}
	if lease.LastBlockHash == nil || header.ParentHash != *lease.LastBlockHash {
		return s.handleReorg(ctx, lease, heads, header.ParentHash)
	}
	if err := s.followsParent(ctx, lease, header); err != nil {
		return Result{}, s.fail(ctx, lease, heads, readFailureCode(err), err)
	}
	if header.Position == heads.Observed.Position && header.Hash != heads.Observed.Hash {
		// An RPC pool answers Heads and Block a block apart: a stale tip, not a fork. Retry.
		return Result{}, s.fail(ctx, lease, heads, "node_head_hash_mismatch", errors.New("node block hash differs from observed head hash"))
	}
	if block.decodeErr != nil {
		return Result{}, s.fail(ctx, lease, heads, "decode_failed", block.decodeErr)
	}

	blockID := uuid.New()
	transactions := make([]canonical.Transaction, 0, len(block.transactions))
	rows := 0
	for _, decoded := range block.transactions {
		eventTime := header.BlockTime
		transaction, canonicalErr := CanonicalTransaction(decoded, &blockID, &eventTime)
		if canonicalErr != nil {
			return Result{}, s.fail(ctx, lease, heads, "canonical_mapping_failed", canonicalErr)
		}
		transactions = append(transactions, transaction)
		rows++
		for _, event := range transaction.Events {
			rows += 1 + len(event.Effects)
		}
	}
	// Free before the write: at a block's maximum the decoded copy is as large as the canonical one.
	block.transactions = nil

	// The block is read: its write may outlast the run, inside the lease renewed for it.
	leased := s.writeLease(rows, 0)
	writeCtx, cancelWrite, err := s.writeContext(ctx, lease, leased)
	if err != nil {
		return Result{}, s.fail(context.WithoutCancel(ctx), lease, heads, "commit_failed", err)
	}
	defer cancelWrite()
	result, conflict, err := s.commitBlock(writeCtx, lease, heads, header, blockID, transactions)
	if conflict != nil {
		return Result{}, errors.Join(conflict, s.halt(ctx, lease, heads, "canonical_content_conflict", conflict))
	}
	if err != nil {
		if errors.Is(writeCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: block %d was read, but its write did not finish inside the scanner's %s lease "+
				"(database load or lock waits, not the node); the next run writes it again under a %s lease: %w",
				ErrWriteInterrupted, position, leased, s.cutWrite(leased), err)
		}
		return Result{}, s.fail(writeCtx, lease, heads, "commit_failed", err)
	}
	s.cuts.Store(0)
	return result, nil
}

// A halt: the node is far below the checkpoint on a chain it did not commit. Nothing moves until an operator acts.
const NodeHeadBelowCheckpoint = "node_head_below_checkpoint"

// Past the deepest rewind the scanner follows, a head that is not the block this network committed at its position, or
// below every block it holds (a chain that restarted), is on no chain this checkpoint is on. Within it, on the committed
// block, or at a position Retention pruned (it keeps the oldest block), the node is only behind.
func (s *Scanner[O]) nodeLostTheChain(ctx context.Context, last int64, head Head) (bool, error) {
	position, err := persistentPosition(head.Position)
	if err != nil || last-position <= int64(s.config.MaxReorgDepth) { //nolint:gosec // G115: NewScanner refused one past MaxInt64
		return false, err
	}
	var committed struct {
		Hash  *string `gorm:"column:block_hash"`
		Below bool    `gorm:"column:below"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT (SELECT block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical')
		           AS block_hash,
		       EXISTS (SELECT 1 FROM chain_blocks WHERE blockchain_id = ? AND position < ? AND status = 'canonical')
		           AS below`,
		s.config.BlockchainID, position, s.config.BlockchainID, position).Scan(&committed).Error; err != nil {
		return false, fmt.Errorf("read the block committed at the node's head %d: %w", position, err)
	}
	if committed.Hash == nil {
		return !committed.Below, nil
	}
	return *committed.Hash != head.Hash, nil
}

// The parent is the checkpoint's last block, whose hash the block just named.
func (s *Scanner[O]) followsParent(ctx context.Context, lease models.ChainSyncCheckpoint, header BlockHeader) error {
	if s.config.FollowsParent == nil {
		return nil
	}
	var parent struct{ Metadata json.RawMessage }
	if err := s.db.WithContext(ctx).Raw(`SELECT metadata FROM chain_blocks WHERE id = ?`, *lease.LastBlockID).
		Scan(&parent).Error; err != nil {
		return fmt.Errorf("read block %d's parent: %w", header.Position, err)
	}
	return s.config.FollowsParent(parent.Metadata, header)
}

// The configured lease, or longer for a write of more rows, or a rewind of more transactions, than it holds; doubled
// for each write or rewind in a row its lease cut, up to maximumGrownLease.
func (s *Scanner[O]) writeLease(rows, reversals int) time.Duration {
	sized := max(s.config.LeaseDuration,
		s.config.CleanupTimeout+time.Duration(rows)*rowWriteBudget+time.Duration(reversals)*reversalWriteBudget)
	leased := sized
	for range s.cuts.Load() {
		leased = min(2*leased, max(sized, maximumGrownLease))
	}
	return leased
}

// Counts a write or rewind its lease cut; returns the lease the next one gets, at most double this one.
func (s *Scanner[O]) cutWrite(leased time.Duration) time.Duration {
	if leased < maximumGrownLease {
		s.cuts.Add(1)
	}
	return min(2*leased, max(leased, maximumGrownLease))
}

// Renews the lease for the block's write and ends the write in time for fail to release it.
func (s *Scanner[O]) writeContext(
	ctx context.Context, lease models.ChainSyncCheckpoint, leased time.Duration,
) (context.Context, context.CancelFunc, error) {
	renewCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	renewed := time.Now()
	result := s.db.WithContext(renewCtx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_expires_at = CURRENT_TIMESTAMP + (? * INTERVAL '1 microsecond'),
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP AND halted_at IS NULL
	`, leased.Microseconds(), lease.ID, s.config.Owner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return nil, nil, fmt.Errorf("renew the lease for the block's write: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return nil, nil, ErrLeaseLost
	}
	// Only the run's deadline is lifted: a shutdown still stops the write.
	writeCtx, cancelWrite := tasks.Lift(ctx, renewed.Add(leased-s.config.CleanupTimeout))
	return writeCtx, cancelWrite, nil
}

// Reused only below their observed head, so the step at the tip, and every tip check, asks the node.
func (s *Scanner[O]) stepHeads(ctx context.Context, next int64) (Heads, error) {
	if s.config.HeadsReuse > 0 {
		s.headsMu.Lock()
		heads, at := s.heads, s.headsAt
		s.headsMu.Unlock()
		reusable := uint64(next) < heads.Observed.Position //nolint:gosec // G115: validateCheckpoint held next above 0
		if !at.IsZero() && time.Since(at) < s.config.HeadsReuse && reusable {
			return heads, nil
		}
	}
	heads, err := s.source.Heads(ctx)
	if err == nil && s.config.HeadsReuse > 0 {
		s.headsMu.Lock()
		s.heads, s.headsAt = heads, time.Now()
		s.headsMu.Unlock()
	}
	return heads, err
}

// Locks NO KEY UPDATE so an in-flight confirmation (KEY SHARE) cannot make the claim skip the row;
// the reorg fence and the rewind still exclude it because they lock FOR UPDATE.
func (s *Scanner[O]) claim(ctx context.Context) (models.ChainSyncCheckpoint, error) {
	const maximumAdoptions = 3
	for adoptions := 0; ; adoptions++ {
		checkpoint, adoptTo, err := s.claimOnce(ctx)
		if err != nil || adoptTo == 0 {
			return checkpoint, err
		}
		if adoptions >= maximumAdoptions {
			return models.ChainSyncCheckpoint{}, fmt.Errorf(
				"%w: checkpoint moved to revision %d while this scanner was adopting",
				ErrAllowlistRevisionDrift, adoptTo)
		}
		if err := s.adopt(ctx, adoptTo); err != nil {
			return models.ChainSyncCheckpoint{}, fmt.Errorf(
				"%w: checkpoint is at revision %d, this scanner is pinned to %d and could not adopt it: %v",
				ErrAllowlistRevisionDrift, adoptTo, s.Revision(), err)
		}
	}
}

// A non-zero adoptTo: the claim missed only because the checkpoint adopted that newer revision.
func (s *Scanner[O]) claimOnce(ctx context.Context) (models.ChainSyncCheckpoint, int64, error) {
	leaseMicros := s.config.LeaseDuration.Microseconds()
	pinned := s.Revision()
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
		          -- A pending admission holds it shared: start no step, so it adopts once this lease ends.
		          AND pg_try_advisory_xact_lock(`+sqlfrag.AdmissionLockKey+`)
		        FOR NO KEY UPDATE SKIP LOCKED
		        LIMIT 1
		 )
		RETURNING checkpoint.*
	`, s.config.Owner, leaseMicros, s.config.BlockchainID, s.config.Stream, pinned,
		s.config.BlockchainID).Scan(&checkpoint)
	if result.Error != nil {
		return models.ChainSyncCheckpoint{}, 0, fmt.Errorf("claim the scanner checkpoint: %w", result.Error)
	}
	if result.RowsAffected == 1 {
		return checkpoint, 0, nil
	}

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
		return models.ChainSyncCheckpoint{}, 0, fmt.Errorf("inspect the scanner checkpoint: %w", err)
	}
	if !state.Exists {
		return models.ChainSyncCheckpoint{}, 0, ErrNotProvisioned
	}
	if state.HaltedAt != nil {
		return models.ChainSyncCheckpoint{}, 0, ErrHalted
	}
	if state.AllowlistRevision != pinned {
		// Adoption only moves forward; a checkpoint behind this scanner is a provisioning fault.
		s.mu.RLock()
		canAdopt := s.reload != nil
		s.mu.RUnlock()
		if canAdopt && state.AllowlistRevision > pinned {
			return models.ChainSyncCheckpoint{}, state.AllowlistRevision, nil
		}
		return models.ChainSyncCheckpoint{}, 0, fmt.Errorf(
			"%w: checkpoint is at revision %d, this scanner is pinned to %d",
			ErrAllowlistRevisionDrift, state.AllowlistRevision, pinned)
	}
	return models.ChainSyncCheckpoint{}, 0, ErrLeaseUnavailable
}

func (s *Scanner[O]) commitSkippedPosition(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	position int64,
) (Result, error) {
	// Provisioning always anchors a real block, so a missing anchor is corruption.
	if lease.LastBlockID == nil || lease.LastBlockHash == nil {
		return Result{}, s.halt(ctx, lease, heads, "skip_without_anchor",
			errors.New("cannot skip a position before any block anchors the checkpoint"))
	}
	lag := max(int64(heads.Observed.Position)-position, 0) //nolint:gosec // G115: validateHeads held it to MaxInt64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease, advanceLock); err != nil {
			return err
		}
		// A skipped position cannot be the parent of anything.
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
	header BlockHeader,
	blockID uuid.UUID,
	transactions []canonical.Transaction,
) (Result, *canonical.ContentConflictError, error) {
	position, _ := persistentPosition(header.Position)
	var writeResult canonical.Result
	var conflict *canonical.ContentConflictError
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease, advanceLock); err != nil {
			return err
		}
		bound, err := boundTags(tx, s.config.BlockchainID, heads, &header)
		if err != nil {
			return err
		}
		finality := finalityAt(bound, header.Position)
		// Read under the lease lock: wallet activation freezes its history boundary under FOR UPDATE, which this
		// lock excludes, so a wallet this misses gets a boundary at or above this block.
		tracked, err := s.trackedAddresses(tx)
		if err != nil {
			return err
		}
		transactions = keepTracked(transactions, tracked)
		block, err := ensureCanonicalBlock(tx, s.config.BlockchainID, s.config.Stream, header, false)
		if err != nil {
			return err
		}
		if block.ID != blockID {
			for index := range transactions {
				transactions[index].Block.ID = &block.ID
			}
		}
		// Empty blocks cross the policy fence too, or a policy change would go unseen until a monetary tx.
		writeResult, err = s.writer.WriteTx(ctx, tx, canonical.Batch{
			BlockchainID: s.config.BlockchainID, AllowlistRevision: s.Revision(),
			Source: models.ChainEventSourceNode, Provider: s.config.Provider,
			Status: models.ChainEventStatusCanonical, Finality: finality,
			Transactions: transactions,
		})
		if errors.As(err, &conflict) {
			return conflict
		}
		if err != nil {
			return err
		}
		next := position + 1
		lag := int64(heads.Observed.Position) - position //nolint:gosec // G115: validateHeads held it to MaxInt64
		return updateCheckpointSuccess(tx, lease, heads, next, block.ID, header.Hash, lag)
	})
	if conflict != nil {
		return Result{}, conflict, conflict
	}
	if err != nil {
		return Result{}, nil, err
	}
	return Result{Outcome: OutcomeBlock, Position: &position, NextPosition: position + 1, Canonical: writeResult}, nil, nil
}

// Derived wallets plus the bound treasury. It is also the Bitcoin UTXO lane's owned set, so the scanner never stores
// less than any lane reads.
func (s *Scanner[O]) trackedAddresses(tx *gorm.DB) (map[string]struct{}, error) {
	addresses, err := TrackedAddresses(tx, s.config.BlockchainID)
	if err != nil {
		return nil, err
	}
	tracked := make(map[string]struct{}, len(addresses))
	for _, address := range addresses {
		if s.config.AddressMode == canonical.AddressCaseInsensitive {
			// The writer's resolveWallet compares lower(btrim(stored)).
			address = strings.ToLower(strings.TrimSpace(address))
		}
		tracked[address] = struct{}{}
	}
	return tracked, nil
}

// The addresses as stored; the re-anchor door proves a gap holds nothing for exactly these.
func TrackedAddresses(tx *gorm.DB, blockchainID uuid.UUID) ([]string, error) {
	var rows []struct{ Address string }
	if err := tx.Raw(`
		SELECT wallet.address FROM wallets AS wallet
		  JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		 WHERE meta.blockchain_id = ?
		UNION
		SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?
	`, blockchainID, blockchainID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load tracked addresses: %w", err)
	}
	addresses := make([]string, 0, len(rows))
	for _, row := range rows {
		addresses = append(addresses, row.Address)
	}
	return addresses, nil
}

// For the re-anchor door: the finalized block a resumed scanner's parent check starts from.
func EnsureAnchorBlock(tx *gorm.DB, blockchainID uuid.UUID, stream string, anchor BlockHeader) (models.ChainBlock, error) {
	return ensureCanonicalBlock(tx, blockchainID, stream, anchor, true)
}

// By effect or by envelope party: settlement joins by tx_hash, so our own sends are always kept.
func keepTracked(transactions []canonical.Transaction, tracked map[string]struct{}) []canonical.Transaction {
	kept := make([]canonical.Transaction, 0, len(transactions))
	for _, transaction := range transactions {
		if touchesTracked(transaction, tracked) {
			kept = append(kept, transaction)
		}
	}
	return kept
}

func touchesTracked(transaction canonical.Transaction, tracked map[string]struct{}) bool {
	for _, party := range []*string{transaction.SenderAddress, transaction.RecipientAddress} {
		if party == nil {
			continue
		}
		if _, ok := tracked[*party]; ok {
			return true
		}
	}
	for _, event := range transaction.Events {
		for _, effect := range event.Effects {
			if _, ok := tracked[effect.Address]; ok {
				return true
			}
		}
	}
	return false
}

func (s *Scanner[O]) handleReorg(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	nodeHashAtTip string,
) (Result, error) {
	// Fence spends before investigating ancestry; only a successful rewind clears it.
	if err := s.markReorgPending(ctx, lease); err != nil {
		return Result{}, s.fail(ctx, lease, heads, "reorg_fence_failed", err)
	}
	ancestor, depth, haltReason, err := s.findCommonAncestor(ctx, lease, nodeHashAtTip)
	if err != nil {
		return Result{}, s.fail(ctx, lease, heads, "read_reorg_ancestor_failed", err)
	}
	if haltReason != "" {
		// A cleared halt reads every header again.
		s.walk = reorgWalk{}
		return Result{Outcome: OutcomeHalted, NextPosition: lease.NextPosition}, s.halt(ctx, lease, heads, haltReason, errors.New(haltReason))
	}
	// Taking back a large posted payment may outlast the run, as a block's write may: it gets the renewed lease, sized
	// by the events it orphans and their effects (the triggers re-sum each), and by the transactions it takes back,
	// counted per block by index whatever the statistics.
	var orphaned struct{ Rows, Transactions int }
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(sum(counted.rows), 0) AS rows, COALESCE(sum(counted.transactions), 0) AS transactions
		  FROM chain_blocks AS block
		 CROSS JOIN LATERAL (
		       SELECT (SELECT count(*) FROM chain_events AS event WHERE event.block_id = block.id) +
		              (SELECT count(*) FROM (
		                   SELECT event.id FROM chain_events AS event WHERE event.block_id = block.id OFFSET 0) AS event
		                CROSS JOIN LATERAL (
		                   SELECT 1 FROM chain_effects AS effect WHERE effect.event_id = event.id OFFSET 0) AS effect)
		                AS rows,
		              (SELECT count(*) FROM chain_transactions AS transaction
		                WHERE transaction.inclusion_block_id = block.id) AS transactions) AS counted
		 WHERE block.blockchain_id = ? AND block.position > ? AND block.position < ? AND block.status = 'canonical'`,
		s.config.BlockchainID, ancestor.Position, lease.NextPosition).
		Scan(&orphaned).Error; err != nil {
		return Result{}, s.fail(ctx, lease, heads, "reorg_rewind_failed", fmt.Errorf("count the events to orphan: %w", err))
	}
	leased := s.writeLease(orphaned.Rows, orphaned.Transactions)
	writeCtx, cancelWrite, err := s.writeContext(ctx, lease, leased)
	if err != nil {
		return Result{}, s.fail(context.WithoutCancel(ctx), lease, heads, "reorg_rewind_failed", err)
	}
	defer cancelWrite()
	// A rewind signals a fatal halt by error, not by outcome.
	if err := s.rewind(writeCtx, lease, heads, ancestor, depth); err != nil {
		// Cut by its lease or a shutdown, it rolled back whole: the next run rewinds again, never a halt.
		if writeCtx.Err() != nil {
			if errors.Is(writeCtx.Err(), context.DeadlineExceeded) {
				err = fmt.Errorf("%w: the rewind to block %d did not finish inside the scanner's %s lease "+
					"(database load or lock waits, not the node); the next run rewinds again under a %s lease: %w",
					ErrWriteInterrupted, ancestor.Position, leased, s.cutWrite(leased), err)
			}
			return Result{}, s.fail(writeCtx, lease, heads, "reorg_rewind_failed", err)
		}
		var fatal *fatalReorgError
		// Losing a lock race with a concurrent case resolution is retried by the next step, never a halt.
		if errors.As(err, &fatal) && !lostLockRace(err) {
			return Result{Outcome: OutcomeHalted, NextPosition: lease.NextPosition}, s.halt(ctx, lease, heads, fatal.reason, fatal)
		}
		return Result{}, s.fail(writeCtx, lease, heads, "reorg_rewind_failed", err)
	}
	s.cuts.Store(0)
	return Result{Outcome: OutcomeRewound, Position: &ancestor.Position, NextPosition: ancestor.Position + 1, ReorgDepth: depth}, nil
}

func (s *Scanner[O]) markReorgPending(ctx context.Context, lease models.ChainSyncCheckpoint) error {
	fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ReorgFenceWaitTimeout)
	defer cancel()
	return s.db.WithContext(fenceCtx).Transaction(func(tx *gorm.DB) error {
		// The UPDATE's own lock would pass a reader's KEY SHARE: the fence lands only after every reader acting on
		// the checkpoint, so the rewind behind it stamps after their writes.
		if err := lockLease(tx, lease, rewindLock); err != nil {
			return err
		}
		result := tx.Exec(`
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
			return fmt.Errorf("persist the reorg spend fence: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

type blockAnchor struct {
	ID         uuid.UUID
	Position   int64
	BlockHash  string
	ParentHash *string
}

// Walks stored blocks, not positions: a chain that skips positions (Solana) would halt on
// its first reorg. depth counts blocks walked, not the position delta.
func (s *Scanner[O]) findCommonAncestor(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	nodeHashAtTip string,
) (blockAnchor, uint64, string, error) {
	// A bound, not a block: the checkpoint may have advanced past empty slots.
	position, depth := lease.NextPosition-1, uint64(0)
	if lease.LastBlockID != nil && s.walk.tip == *lease.LastBlockID && s.walk.node == nodeHashAtTip {
		position, depth = s.walk.position, s.walk.depth+1
	}
	for ; depth <= s.config.MaxReorgDepth; depth++ {
		if err := ctx.Err(); err != nil {
			return blockAnchor{}, depth, "", err
		}
		var stored blockAnchor
		// Depth 0 admits the tip itself; deeper must strictly descend or it revisits the same block.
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
			// Depth 0: the checkpoint points into empty space; deeper: no stored block agrees.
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
			header, err := s.source.Header(ctx, uint64(stored.Position)) //nolint:gosec // G115: chain_blocks holds positions >= 0
			if errors.Is(err, ErrNoBlockAtPosition) {
				// At confirmed commitment a Solana slot can lose its block: a disagreement, keep descending.
				header, err = BlockHeader{}, nil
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
		s.walk = reorgWalk{tip: *lease.LastBlockID, node: nodeHashAtTip, position: position, depth: depth}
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
		if err := lockLease(tx, lease, rewindLock); err != nil {
			return err
		}
		if s.config.Rewound != nil {
			// Before the blocks: a family's lane holds its cursor while it locks them.
			// The checkpoint, then this cursor, as a history page locks them; a 40P01 here rolls back whole and is retried.
			if err := s.config.Rewound(tx, ancestor.Position+1); err != nil {
				return err
			}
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
		if uint64(len(blocks)) != depth {
			return &fatalReorgError{reason: "canonical_reorg_range_changed"}
		}
		// Continuity is checked by parent hash, not position: skipped slots look discontinuous.
		olderHash := ancestor.BlockHash
		olderPosition := ancestor.Position
		for _, block := range slices.Backward(blocks) {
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
		affected := make([]string, 0, len(affectedTransactions))
		for _, transaction := range affectedTransactions {
			affectedTransactionIDs = append(affectedTransactionIDs, transaction.ID)
			affected = append(affected, transaction.ID.String())
			if transaction.State == models.ChainTransactionStateConfirmed {
				confirmedTransactions = append(confirmedTransactions, transaction.ID)
			}
		}
		confirmedReverted = int64(len(confirmedTransactions))
		if confirmedReverted != 0 && s.config.ReorgProjector == nil {
			return &fatalReorgError{reason: "confirmed_reorg_projector_unavailable"}
		}
		// Read after the locks: a confirmation committed while this rewind waited is earlier than its revert.
		reorgTime, err := dbclock.Wall(tx)
		if err != nil {
			return fmt.Errorf("read reorg database time: %w", err)
		}
		// One array parameter: a list binds one per transaction, and past 65,535 the database refuses the statement.
		transactionUpdate := tx.Model(&models.ChainTransaction{}).
			Where("blockchain_id = ? AND id = ANY (?::uuid[])", s.config.BlockchainID, sqlfrag.TextArray(affected)).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count":   0,
				"remaining_confirmation_count": gorm.Expr("required_confirmation_count"),
				"progress_percent":             0,
				"required_position":            nil, "processed_position": nil,
				"confirmation_calculated_at": reorgTime,
				"scanner_stale":              true, "scanner_lag": nil,
				"reverted_at": reorgTime, "updated_at": reorgTime,
			})
		if transactionUpdate.Error != nil {
			return fmt.Errorf("revert the chain transactions: %w", transactionUpdate.Error)
		}
		if transactionUpdate.RowsAffected != int64(len(affectedTransactionIDs)) {
			return errors.New("the reorg's transaction set changed while locked")
		}
		// Not only confirmed ones: a withdrawal linked while its transaction confirms would strand its holds.
		if s.config.ReorgProjector != nil {
			for _, transactionID := range affectedTransactionIDs {
				if err := s.config.ReorgProjector.ReverseReorgTx(ctx, tx, transactionID, reorgTime); err != nil {
					return &fatalReorgError{
						reason: "reorg_projection_failed",
						err:    fmt.Errorf("project reverted transaction %s: %w", transactionID, err),
					}
				}
			}
		}

		if err := tx.Model(&models.ChainEvent{}).
			Where("blockchain_id = ? AND status <> ?", s.config.BlockchainID, models.ChainEventStatusOrphaned).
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
				"status":   models.ChainEventStatusOrphaned,
				"finality": models.ChainFinalityProvisional,
				// The writer holds the block to this answer if a later reorg brings it back.
				"rewound_from": gorm.Expr(`COALESCE(rewound_from, '{}') || jsonb_build_object(block_hash, (
					SELECT jsonb_build_object('succeeded', succeeded, 'fee', fee::text, 'raw_fee', raw_fee)
					  FROM chain_transactions WHERE id = chain_events.chain_transaction_id))`),
				"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
			}).Error; err != nil {
			return fmt.Errorf("orphan the chain events: %w", err)
		}
		for _, block := range blocks {
			if err := tx.Model(&models.ChainBlock{}).Where("id = ? AND status = ?", block.ID, models.ChainBlockStatusCanonical).
				Updates(map[string]any{
					"status":     models.ChainBlockStatusOrphaned,
					"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
				}).Error; err != nil {
				return fmt.Errorf("orphan block %d: %w", block.Position, err)
			}
		}

		lag := int64(heads.Observed.Position) - ancestor.Position //nolint:gosec // G115: validateHeads held it to MaxInt64
		return updateCheckpointSuccess(tx, lease, heads, ancestor.Position+1, ancestor.ID, ancestor.BlockHash, lag)
	})
}

func (s *Scanner[O]) finishNoWork(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockLease(tx, lease, advanceLock); err != nil {
			return err
		}
		return updateCheckpointSuccess(tx, lease, heads, lease.NextPosition, *lease.LastBlockID, *lease.LastBlockHash, 0)
	})
}

// Any failure marks the checkpoint stale until the next successful step; a step cut short by its own context does not.
// Both store the head the step read (zero heads: none), so a wedge shows how far behind it is.
func (s *Scanner[O]) fail(
	ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads, code string, cause error,
) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	var mark *string
	outcome := fmt.Errorf("%s: %w", code, cause)
	if ctx.Err() != nil {
		outcome = fmt.Errorf("%s: %w: %w", code, ErrStepInterrupted, cause)
	} else {
		mark = &code
	}
	// Never a head below the stored one, which another node of a pool answers: the checkpoint and the stored safe and
	// finalized tags sit at or under it.
	var head *int64
	var hash *string
	if observed, err := persistentPosition(heads.Observed.Position); err == nil && heads.Observed.Hash != "" &&
		lease.ObservedPosition != nil && observed >= *lease.ObservedPosition {
		head, hash = &observed, &heads.Observed.Hash
	}
	// A reorg's fence cleared the lag: only the rewind sets it again.
	result := s.db.WithContext(cleanupCtx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       observed_position = COALESCE(?::bigint, observed_position),
		       observed_hash = COALESCE(?::text, observed_hash),
		       node_heads_observed_at = CASE WHEN ?::bigint IS NULL THEN node_heads_observed_at ELSE CURRENT_TIMESTAMP END,
		       scanner_lag = CASE WHEN scanner_lag IS NOT NULL THEN COALESCE(?::bigint - next_position + 1, scanner_lag) END,
		       scanner_stale = scanner_stale OR ?::text IS NOT NULL,
		       last_error = COALESCE(?::text, last_error), updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP
	`, head, hash, head, head, mark, mark, lease.ID, s.config.Owner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return errors.Join(outcome, fmt.Errorf("persist the scanner failure: %w", result.Error))
	}
	if result.RowsAffected != 1 {
		return errors.Join(outcome, ErrLeaseLost)
	}
	return outcome
}

func (s *Scanner[O]) halt(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads, reason string, cause error) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	return s.haltWithContext(cleanupCtx, lease, heads, reason, cause)
}

func (s *Scanner[O]) haltWithContext(ctx context.Context, lease models.ChainSyncCheckpoint, heads Heads, reason string, cause error) error {
	headErr := validateHeads(heads)
	if headErr == nil {
		heads, headErr = checkpointTags(s.db.WithContext(ctx), lease, heads, lease.NextPosition)
	}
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
		return errors.Join(cause, fmt.Errorf("persist the scanner halt: %w", result.Error))
	}
	if result.RowsAffected != 1 {
		return errors.Join(cause, ErrLeaseLost)
	}
	return fmt.Errorf("%w: %s: %v", ErrHalted, reason, cause)
}

func (s *Scanner[O]) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.config.CleanupTimeout)
}

// Readers act under FOR KEY SHARE: a step that adds a block must not wait for them, nor they for it,
// but the reorg fence and the rewind behind it orphan blocks they may act on, so both wait for every one of them.
const (
	advanceLock = "FOR NO KEY UPDATE"
	rewindLock  = "FOR UPDATE"
)

func lockLease(tx *gorm.DB, lease models.ChainSyncCheckpoint, strength string) error {
	var locked struct{ ID uuid.UUID }
	result := tx.Raw(`
		SELECT id
		  FROM chain_sync_checkpoints
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP AND halted_at IS NULL
		 `+strength, lease.ID, lease.LeaseOwner, lease.LeaseAcquiredAt).Scan(&locked)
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
	heads, err := checkpointTags(tx, lease, heads, nextPosition)
	if err != nil {
		return err
	}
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
		if incumbent.Status != models.ChainBlockStatusCanonical {
			if err := tx.Model(&models.ChainBlock{}).Where("id = ?", incumbent.ID).Updates(map[string]any{
				"status": models.ChainBlockStatusCanonical, "updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
			}).Error; err != nil {
				return models.ChainBlock{}, err
			}
			incumbent.Status = models.ChainBlockStatusCanonical
		}
		return incumbent, nil
	}
	if !errors.Is(load.Error, gorm.ErrRecordNotFound) {
		return models.ChainBlock{}, load.Error
	}
	// Chain metadata (Solana's block height) rides along; the stream wins a key collision.
	fields := make(map[string]any, len(anchor.Metadata)+2)
	maps.Copy(fields, anchor.Metadata)
	fields["stream"] = stream
	if bootstrap {
		fields["bootstrap_anchor"] = true
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return models.ChainBlock{}, fmt.Errorf("encode block %d metadata: %w", position, err)
	}
	metadata := datatypes.JSON(encoded)
	hash, parent, blockTime := anchor.Hash, anchor.ParentHash, anchor.BlockTime.UTC()
	record := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, ParentHash: &parent, BlockTime: &blockTime,
		Status: models.ChainBlockStatusCanonical, Metadata: metadata,
	}
	// Stamped by the database's clock: a recovery compares when a block was stored with its opening.
	if err := tx.Omit(clause.Associations, "CreatedAt", "UpdatedAt").Create(&record).Error; err != nil {
		return models.ChainBlock{}, fmt.Errorf("insert canonical block %d: %w", position, err)
	}
	return record, nil
}

func validateCheckpoint(checkpoint models.ChainSyncCheckpoint) error {
	if checkpoint.ID == uuid.Nil || checkpoint.NextPosition <= 0 || checkpoint.LastBlockID == nil ||
		*checkpoint.LastBlockID == uuid.Nil || checkpoint.LastBlockHash == nil || strings.TrimSpace(*checkpoint.LastBlockHash) == "" ||
		checkpoint.LeaseOwner == nil || checkpoint.LeaseAcquiredAt == nil || checkpoint.LeaseExpiresAt == nil {
		return errors.New("incomplete checkpoint anchor or lease")
	}
	return nil
}

func validateHeads(heads Heads) error {
	if strings.TrimSpace(heads.Observed.Hash) == "" {
		return errors.New("the observed head hash is required")
	}
	if _, err := persistentPosition(heads.Observed.Position); err != nil {
		return err
	}
	if heads.Safe != nil {
		if strings.TrimSpace(heads.Safe.Hash) == "" || heads.Safe.Position > heads.Observed.Position {
			return errors.New("invalid safe head")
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
			return errors.New("invalid finalized head")
		}
		if _, err := persistentPosition(heads.Finalized.Position); err != nil {
			return err
		}
	}
	return nil
}

// A tag counts only where its hash is the canonical block at its position, as a pool can answer one from
// another branch; one past the blocks held binds nothing yet. block is the one a commit is writing, not yet stored.
func boundTags(tx *gorm.DB, blockchainID uuid.UUID, heads Heads, block *BlockHeader) (Heads, error) {
	for _, tag := range []**Head{&heads.Safe, &heads.Finalized} {
		head := *tag
		if head == nil {
			continue
		}
		if block != nil && head.Position == block.Position {
			if head.Hash != block.Hash {
				*tag = nil
			}
			continue
		}
		var held int64
		if err := tx.Raw(`
			SELECT count(*) FROM chain_blocks
			 WHERE blockchain_id = ? AND position = ? AND block_hash = ? AND status = 'canonical'`,
			blockchainID, int64(min(head.Position, math.MaxInt64)), head.Hash).Scan(&held).Error; err != nil {
			return Heads{}, fmt.Errorf("find a tagged head's block: %w", err)
		}
		if held == 0 {
			*tag = nil
		}
	}
	return heads, nil
}

// The tags a step or a halt stores: those that bind. A finalized block does not reorg: a read binding no finalized tag
// at or below the last block keeps the stored one while its block is canonical and the observed head is not below it,
// or a prune past a tag that trails the window would unbind finality for good. A scanner behind the tag keeps none, so
// the prune holds only the window while it catches up.
func checkpointTags(tx *gorm.DB, lease models.ChainSyncCheckpoint, heads Heads, nextPosition int64) (Heads, error) {
	named := heads.Finalized
	heads, err := boundTags(tx, lease.BlockchainID, heads, nil)
	if err != nil {
		return Heads{}, err
	}
	next := uint64(nextPosition) //nolint:gosec // G115: positions are never negative
	if stored := lease.FinalizedPosition; stored != nil && lease.FinalizedHash != nil && heads.Finalized == nil &&
		(named == nil || named.Position < next) && uint64(*stored) <= heads.Observed.Position { //nolint:gosec // G115: as above
		keep := Head{Position: uint64(*stored), Hash: *lease.FinalizedHash} //nolint:gosec // G115: as above
		kept, err := boundTags(tx, lease.BlockchainID, Heads{Finalized: &keep}, nil)
		if err != nil {
			return Heads{}, err
		}
		heads.Finalized = kept.Finalized
		// Finalized never passes safe: a safe tag below it gives way.
		if heads.Safe != nil && kept.Finalized != nil && heads.Safe.Position < kept.Finalized.Position {
			heads.Safe = nil
		}
	}
	return heads, nil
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
		return 0, errors.New("position exceeds the persistence range")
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

// A deadlock (40P01) or serialization failure (40001): the database rolled the rewind back whole.
func lostLockRace(err error) bool {
	var database *pgconn.PgError
	return errors.As(err, &database) && (database.Code == "40P01" || database.Code == "40001")
}
