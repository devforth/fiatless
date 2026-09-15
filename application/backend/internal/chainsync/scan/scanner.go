package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/dbclock"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maximumDefaultCleanupTimeout = 5 * time.Second

// ReorgFenceWaitTimeout bounds persisting the pre-rewind spend fence while an
// authorized network send drains; the outbound and sweep workers refuse a
// broadcast budget that does not fit inside it.
const ReorgFenceWaitTimeout = 3 * time.Minute

var (
	ErrInvalidConfiguration = errors.New("invalid canonical live scanner configuration")
	ErrNotProvisioned       = errors.New("canonical live scanner checkpoint is not provisioned")
	ErrLeaseUnavailable     = errors.New("canonical live scanner lease is unavailable")
	// ErrAllowlistRevisionDrift means the checkpoint adopted a different
	// allowlist revision than this scanner is pinned to and the scanner could
	// not follow it: it has no Reloader, the reload failed, or the checkpoint
	// is behind it. The decoder's token map is stale and the tick fails loudly
	// until a reload succeeds or the process restarts. It is distinct from
	// ErrLeaseUnavailable, which Drain treats as benign contention.
	ErrAllowlistRevisionDrift = errors.New(
		"canonical live scanner checkpoint adopted a different allowlist revision",
	)
	// ErrNoBlockAtPosition reports that a position PERMANENTLY holds no block
	// (a Solana slot whose leader produced nothing) and is the only way a
	// Source may ask the scanner to advance past one. A Source must never
	// return it for a block it merely could not fetch: a transient failure
	// mapped to a skip silently loses every deposit in the block.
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

// Decoder is immutable and pinned to one allowlist revision. The scanner
// swaps the whole decoder when the checkpoint adopts a newer revision; a
// decoder never mutates in place.
type Decoder[O any] interface {
	Decode(O) (DecodedTransaction, error)
}

// Reloader builds the decoder for the allowlist revision the checkpoint has
// adopted since this scanner last pinned one. It runs between claims, on the
// scanner's goroutine, and must return a decoder for exactly that revision:
// a loader that read a different revision returns an error and the scanner
// tries again on its next tick rather than decoding with the wrong token map.
type Reloader[O any] func(ctx context.Context, revision int64) (Decoder[O], error)

// Writer is the transaction-bound canonical monetary writer (*canonical.Writer
// in production).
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
	// AddressMode is how stored custody addresses compare to decoded effect
	// addresses and must equal the canonical writer's mode for this network:
	// EVM stores EIP-55 mixed case and decodes lowercase; base58 and bech32
	// chains must never fold. Zero is AddressExact.
	AddressMode canonical.AddressMode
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
	db     *gorm.DB
	source Source[O]
	writer Writer
	config Config

	// mu guards the two things adoption swaps together: the decoder and the
	// revision it was built for. Everything else is immutable after
	// construction. A tick reads both after its claim and before its commit,
	// and adoption only happens inside claim, so one tick never straddles two
	// revisions.
	mu       sync.RWMutex
	decoder  Decoder[O]
	revision int64
	reload   Reloader[O]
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
		config.MaxReorgDepth == 0 ||
		(config.AddressMode != canonical.AddressExact && config.AddressMode != canonical.AddressCaseInsensitive) {
		return nil, ErrInvalidConfiguration
	}
	return &Scanner[O]{
		db: db, source: source, writer: writer, config: config,
		decoder: decoder, revision: config.AllowlistRevision,
	}, nil
}

// SetReloader lets the scanner follow allowlist adoptions in-process: when
// its claim finds the checkpoint at a newer revision, it rebuilds the decoder
// through reload and carries on. Without one, drift is fatal to the tick and
// the process must restart, which is how every scanner behaved before
// tokens could be admitted from the console.
func (s *Scanner[O]) SetReloader(reload Reloader[O]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload = reload
}

// Revision is the allowlist revision this scanner currently decodes with.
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

// adopt swaps in the decoder for revision. The swap is atomic with the
// revision it belongs to, so no read ever pairs a decoder with the wrong
// revision.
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
	slog.Info("canonical scanner adopted allowlist revision",
		"stream", s.config.Stream, "blockchain_id", s.config.BlockchainID,
		"from_revision", pinned, "revision", revision)
	return nil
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
		// Advance past a permanently empty position without writing a block row
		// and without touching last_block_hash: the next real block's ParentHash
		// names the last REAL block, which keeps reorg detection intact.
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
		// Heads and Block are two reads and an RPC pool answers them a block
		// apart routinely; the block is a good child of the anchor, so this is a
		// stale tip, not a fork. Release the lease and read again.
		return Result{}, s.fail(ctx, lease, "node_head_hash_mismatch", errors.New("node block hash differs from observed head hash"))
	}

	blockID := uuid.New()
	transactions := make([]canonical.Transaction, 0, len(envelope.Observations))
	decoder := s.currentDecoder()
	for index, observation := range envelope.Observations {
		if err := ctx.Err(); err != nil {
			return Result{}, s.fail(ctx, lease, "decode_cancelled", err)
		}
		decoded, decodeErr := decoder.Decode(observation)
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

// claim takes the lease. The candidate is locked NO KEY UPDATE so an in-flight
// confirmation decision (KEY SHARE) does not make the claim skip the row; a
// rewind or commit still cannot overlap a decision because lockLease takes
// FOR UPDATE.
func (s *Scanner[O]) claim(ctx context.Context) (models.ChainSyncCheckpoint, error) {
	// Adoption can happen at most a few times per claim: each pass either
	// takes the lease, fails for a reason adoption cannot fix, or moves the
	// scanner to the revision the checkpoint is on and tries once more.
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

// claimOnce is one attempt at the lease. A non-zero adoptTo means the claim
// missed only because the checkpoint adopted that newer revision and the
// scanner has a reloader to follow it with.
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
		        FOR NO KEY UPDATE SKIP LOCKED
		        LIMIT 1
		 )
		RETURNING checkpoint.*
	`, s.config.Owner, leaseMicros, s.config.BlockchainID, s.config.Stream, pinned).Scan(&checkpoint)
	if result.Error != nil {
		return models.ChainSyncCheckpoint{}, 0, fmt.Errorf("claim EVM scanner checkpoint: %w", result.Error)
	}
	if result.RowsAffected == 1 {
		return checkpoint, 0, nil
	}

	// The claim matched nothing; the reasons are not equally benign.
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
		return models.ChainSyncCheckpoint{}, 0, fmt.Errorf("inspect EVM scanner checkpoint: %w", err)
	}
	if !state.Exists {
		return models.ChainSyncCheckpoint{}, 0, ErrNotProvisioned
	}
	if state.HaltedAt != nil {
		return models.ChainSyncCheckpoint{}, 0, ErrHalted
	}
	if state.AllowlistRevision != pinned {
		// Adoption only ever moves a checkpoint forward; a checkpoint BEHIND
		// this scanner is a provisioning fault, never something to follow.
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

// commitSkippedPosition durably advances one position that holds no block,
// writing nothing but the checkpoint.
func (s *Scanner[O]) commitSkippedPosition(
	ctx context.Context,
	lease models.ChainSyncCheckpoint,
	heads Heads,
	position int64,
) (Result, error) {
	// A skip is only representable once a real block anchors the chain;
	// provisioning always establishes one, so this is a corruption check.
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
		// Read under the lease lock: wallet activation freezes its history
		// boundary under the same FOR UPDATE, so a wallet this read cannot see
		// gets a boundary at or above this block and its history walk covers
		// it. A fresh address cannot have been paid before it existed anyway.
		tracked, err := s.trackedAddresses(tx)
		if err != nil {
			return err
		}
		transactions = keepTracked(transactions, tracked)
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
		// Empty blocks still cross the writer's policy fence, or a policy-head
		// change would advance the checkpoint until a monetary transaction
		// exposed the drift.
		writeResult, err = s.writer.WriteTx(ctx, tx, canonical.Batch{
			BlockchainID: s.config.BlockchainID, AllowlistRevision: s.Revision(),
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

// trackedAddresses is every address whose transactions the money lanes must
// see: the wallets this chain derived (every issued deposit wallet attaches to
// one with the same address, which validate_deposit_wallet_attachment pins,
// plus any pre-canonical row) and the custody addresses this deployment signs
// from (wallet_meta.main_wallet, chain_signer_bindings.main_address). It is
// the Bitcoin UTXO lane's owned set, so the scanner never stores less than
// any lane reads.
func (s *Scanner[O]) trackedAddresses(tx *gorm.DB) (map[string]struct{}, error) {
	id := s.config.BlockchainID
	var rows []struct{ Address string }
	if err := tx.Raw(`
		SELECT wallet.address FROM wallets AS wallet
		  JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		 WHERE meta.blockchain_id = ?
		UNION
		SELECT main_wallet FROM wallet_meta WHERE blockchain_id = ?
		UNION
		SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?
	`, id, id, id).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load tracked addresses: %w", err)
	}
	tracked := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		address := row.Address
		if s.config.AddressMode == canonical.AddressCaseInsensitive {
			// The writer's resolveWallet compares lower(btrim(stored)).
			address = strings.ToLower(strings.TrimSpace(address))
		}
		tracked[address] = struct{}{}
	}
	return tracked, nil
}

// keepTracked drops every transaction no tracked address takes part in.
// Participation is by effect, as the writer attributes custody and the history
// lane filters (a token recipient named only in a log counts), or by envelope
// party: withdrawal settlement joins by tx_hash, so a transaction the signer
// sent is kept even when its decoder attributed no effect to the signer.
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
	// The spend fence is persisted as soon as the mismatch is observed, so no
	// balance or outbound worker trusts the old fork while ancestry is
	// investigated. A successful rewind clears it; every failure leaves it set.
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
	// A rewind signals a fatal halt by error, not by outcome.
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

// findCommonAncestor walks back through STORED CANONICAL BLOCKS, not positions:
// a chain that skips positions (Solana) would otherwise halt on its first
// reorg. The returned depth counts blocks walked, not the position delta, and
// rewind compares it against the blocks it locks.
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
			// At depth 0 the checkpoint points into empty space; deeper, the walk
			// ran off the oldest stored block without finding agreement.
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
			// Asked at a position a block IS stored at; a skipped slot has no header.
			header, err := s.source.Header(ctx, uint64(stored.Position))
			if errors.Is(err, ErrNoBlockAtPosition) {
				// At `confirmed` commitment a Solana slot can lose its block: the
				// node disagrees with the stored block, so keep descending.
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
		// Continuity is checked through parent hashes, not positions: a skipped
		// slot makes a perfectly linked range look discontinuous.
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
		reorgTime, err := dbclock.Transaction(tx)
		if err != nil {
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
		// Every affected transaction is projected, not only confirmed ones: a
		// withdrawal linked while its transaction is still confirming would
		// otherwise strand its holds. nil is for scanner tests only.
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

// fail gives the lease back after a step that did not complete. When the
// step's own context is over, the step was cut short by its time budget or a
// shutdown, not refused by the node or the database: the lease still comes
// back, but nothing is marked, because the checkpoint is exactly as the last
// successful step left it. Marking it stale here made every drain that spent
// its whole budget look like a node failure. Otherwise the checkpoint is
// stale until the next successful step and carries the code for the console.
func (s *Scanner[O]) fail(ctx context.Context, lease models.ChainSyncCheckpoint, code string, cause error) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	var mark *string
	outcome := fmt.Errorf("%s: %w", code, cause)
	if ctx.Err() != nil {
		outcome = fmt.Errorf("%s: %w: %w", code, ErrStepInterrupted, cause)
	} else {
		mark = &code
	}
	result := s.db.WithContext(cleanupCtx).Exec(`
		UPDATE chain_sync_checkpoints
		   SET lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       scanner_stale = scanner_stale OR ?::text IS NOT NULL,
		       last_error = COALESCE(?::text, last_error), updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND lease_owner = ? AND lease_acquired_at = ?
		   AND lease_expires_at > CURRENT_TIMESTAMP
	`, mark, mark, lease.ID, s.config.Owner, lease.LeaseAcquiredAt)
	if result.Error != nil {
		return errors.Join(outcome, fmt.Errorf("persist EVM scanner failure: %w", result.Error))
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
	// The chain's own block metadata (Solana's block height) rides beside the
	// stream and the bootstrap mark; the stream wins a key collision.
	fields := make(map[string]any, len(anchor.Metadata)+2)
	for key, value := range anchor.Metadata {
		fields[key] = value
	}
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
