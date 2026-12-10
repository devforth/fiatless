package scan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each network's node reads while it is provisioned: a node that stops answering leaves out that network alone.
var ProvisionReadTimeout = 30 * time.Second

type preparedProvision struct {
	index              int
	identity           provisionIdentity
	heads              Heads
	existingCheckpoint *preparedExistingCheckpoint
	anchor             BlockHeader
	position           int64
}

type provisionIdentity struct {
	db                *gorm.DB
	stream            string
	blockchainID      uuid.UUID
	allowlistRevision int64
	// The scanner reloads its decoder on a newer revision (SetReloader), as its claim does.
	canAdopt bool
}

// Unexported methods: only a real *Scanner can be provisioned.
type ProvisionScanner interface {
	provisionIdentity() provisionIdentity
	prepareProvision(ctx context.Context, index int) (preparedProvision, error)
}

func (s *Scanner[O]) provisionIdentity() provisionIdentity {
	s.mu.RLock()
	canAdopt := s.reload != nil
	s.mu.RUnlock()
	identity := provisionIdentity{db: s.db, stream: s.config.Stream,
		blockchainID: s.config.BlockchainID, allowlistRevision: s.config.AllowlistRevision, canAdopt: canAdopt}
	if s.source == nil {
		identity.db = nil
	}
	return identity
}

type preparedExistingCheckpoint struct {
	id           uuid.UUID
	version      int64
	nextPosition int64
	// The stored anchor's position, with the node's hash there when it serves one.
	anchor BlockHeader
}

type ProvisionBoundary struct {
	BlockchainID      uuid.UUID
	Position          int64
	BlockHash         string
	AllowlistRevision int64
}

// Runs after every boundary is prepared, before the checkpoint transaction starts.
type ProvisionPreflight func(context.Context, []ProvisionBoundary) error

// Pins a failure on one network, so a caller composing several can go on without it.
type NetworkError struct {
	BlockchainID uuid.UUID
	Err          error
}

func (e *NetworkError) Error() string { return e.Err.Error() }

func (e *NetworkError) Unwrap() error { return e.Err }

// Node reads happen before the shared transaction; results keep input order.
func ProvisionAll(ctx context.Context, scanners ...ProvisionScanner) ([]Result, error) {
	return provisionAll(ctx, nil, scanners...)
}

func ProvisionAllWithPreflight(
	ctx context.Context,
	preflight ProvisionPreflight,
	scanners ...ProvisionScanner,
) ([]Result, error) {
	if preflight == nil {
		return nil, fmt.Errorf("%w: provisioning preflight is required", ErrInvalidConfiguration)
	}
	return provisionAll(ctx, preflight, scanners...)
}

// The checkpoint moved between this process's node reads and its transaction: another replica provisioned it first,
// or a scanner advanced it.
type checkpointMoved string

func (moved checkpointMoved) Error() string {
	return "checkpoint " + string(moved) + " after node preflight"
}

const provisionAttempts = 3

// A checkpoint that moved is read from the node again, as a restart would; nothing is persisted until one attempt holds.
func provisionAll(
	ctx context.Context,
	preflight ProvisionPreflight,
	scanners ...ProvisionScanner,
) ([]Result, error) {
	for attempt := 1; ; attempt++ {
		results, err := provisionOnce(ctx, preflight, scanners...)
		var moved checkpointMoved
		if !errors.As(err, &moved) || attempt == provisionAttempts {
			return results, err
		}
	}
}

func provisionOnce(
	ctx context.Context,
	preflight ProvisionPreflight,
	scanners ...ProvisionScanner,
) ([]Result, error) {
	if ctx == nil || len(scanners) == 0 {
		return nil, fmt.Errorf("%w: provisioning requires a context and at least one scanner", ErrInvalidConfiguration)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	db, err := validateProvisionScanners(scanners)
	if err != nil {
		return nil, err
	}
	prepared := make([]preparedProvision, len(scanners))
	for index, scanner := range scanners {
		readCtx, cancel := context.WithTimeout(ctx, ProvisionReadTimeout)
		prepared[index], err = scanner.prepareProvision(readCtx, index)
		cancel()
		if err != nil {
			id := scanner.provisionIdentity().blockchainID
			return nil, &NetworkError{BlockchainID: id, Err: fmt.Errorf("prepare scanner %s: %w", id, err)}
		}
	}
	if preflight != nil {
		boundaries := make([]ProvisionBoundary, len(prepared))
		for index := range prepared {
			boundaries[index] = prepared[index].boundary()
		}
		if err := preflight(ctx, boundaries); err != nil {
			return nil, fmt.Errorf("canonical provisioning preflight: %w", err)
		}
	}

	ordered := append([]preparedProvision(nil), prepared...)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].identity.blockchainID.String() < ordered[j].identity.blockchainID.String()
	})
	results := make([]Result, len(scanners))
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Every network lock in a fixed order before any mutation, so overlapping bundles cannot deadlock.
		for _, provision := range ordered {
			lockKey := provision.identity.blockchainID.String() + ":" + provision.identity.stream
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", lockKey).Error; err != nil {
				return fmt.Errorf("lock checkpoint provisioning for %s: %w", provision.identity.blockchainID, err)
			}
		}
		for index := range ordered {
			result, err := ordered[index].persist(tx)
			if err != nil {
				id := ordered[index].identity.blockchainID
				return &NetworkError{BlockchainID: id, Err: fmt.Errorf("persist scanner %s: %w", id, err)}
			}
			results[ordered[index].index] = result
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (p preparedProvision) boundary() ProvisionBoundary {
	position, hash := p.position, p.anchor.Hash
	if p.existingCheckpoint != nil {
		position = int64(p.existingCheckpoint.anchor.Position) //nolint:gosec // G115: chain_blocks holds positions >= 0
		hash = p.existingCheckpoint.anchor.Hash
	}
	return ProvisionBoundary{
		BlockchainID: p.identity.blockchainID, Position: position,
		BlockHash: hash, AllowlistRevision: p.identity.allowlistRevision,
	}
}

func validateProvisionScanners(scanners []ProvisionScanner) (*gorm.DB, error) {
	var db *gorm.DB
	var pool *sql.DB
	seen := make(map[uuid.UUID]struct{}, len(scanners))
	for index, scanner := range scanners {
		if scanner == nil {
			return nil, fmt.Errorf("%w: scanner %d is not initialized", ErrInvalidConfiguration, index)
		}
		identity := scanner.provisionIdentity()
		if identity.db == nil || identity.blockchainID == uuid.Nil ||
			strings.TrimSpace(identity.stream) == "" {
			return nil, fmt.Errorf("%w: scanner %d is not initialized", ErrInvalidConfiguration, index)
		}
		if _, duplicate := seen[identity.blockchainID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate scanner for blockchain %s", ErrInvalidConfiguration, identity.blockchainID)
		}
		seen[identity.blockchainID] = struct{}{}
		scannerPool, err := identity.db.DB()
		if err != nil || scannerPool == nil {
			return nil, fmt.Errorf("%w: scanner %s has no PostgreSQL connection pool", ErrInvalidConfiguration, identity.blockchainID)
		}
		if index == 0 {
			db, pool = identity.db, scannerPool
			continue
		}
		if scannerPool != pool {
			return nil, fmt.Errorf("%w: scanners do not share one PostgreSQL connection pool", ErrInvalidConfiguration)
		}
	}
	return db, nil
}

func (s *Scanner[O]) prepareProvision(ctx context.Context, index int) (preparedProvision, error) {
	var checkpoint struct {
		ID             uuid.UUID
		Version        int64
		NextPosition   int64
		AnchorPosition *int64
		AnchorHash     *string
	}
	load := s.db.WithContext(ctx).Raw(`
		SELECT checkpoint.id, checkpoint.version, checkpoint.next_position,
		       anchor.position AS anchor_position, anchor.block_hash AS anchor_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  LEFT JOIN chain_blocks AS anchor ON anchor.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?
	`, s.config.BlockchainID, s.config.Stream).Scan(&checkpoint)
	if load.Error != nil {
		return preparedProvision{}, fmt.Errorf("preflight existing canonical checkpoint: %w", load.Error)
	}
	if load.RowsAffected == 1 {
		if checkpoint.ID == uuid.Nil || checkpoint.Version <= 0 || checkpoint.NextPosition <= 0 ||
			checkpoint.AnchorPosition == nil || checkpoint.AnchorHash == nil {
			return preparedProvision{}, fmt.Errorf("%w: existing checkpoint has no valid H/H+1 identity", ErrInvalidConfiguration)
		}
		// The stored anchor, not next_position-1, which may be an empty slot the scanner stepped past.
		anchor := BlockHeader{Position: uint64(*checkpoint.AnchorPosition), Hash: *checkpoint.AnchorHash} //nolint:gosec // G115: chain_blocks holds positions >= 0
		// A preflight checks the node's branch; a fork, empty slot or silent node is the scanner's to resolve.
		if header, err := s.source.Header(ctx, anchor.Position); err == nil && header.Position == anchor.Position {
			anchor.Hash = header.Hash
		}
		return preparedProvision{
			index: index, identity: s.provisionIdentity(),
			existingCheckpoint: &preparedExistingCheckpoint{
				id: checkpoint.ID, version: checkpoint.Version,
				nextPosition: checkpoint.NextPosition, anchor: anchor,
			},
		}, nil
	}

	heads, err := s.source.Heads(ctx)
	if err != nil {
		return preparedProvision{}, fmt.Errorf("read bootstrap heads: %w", err)
	}
	if err := validateHeads(heads); err != nil {
		return preparedProvision{}, err
	}
	anchorPosition := heads.Observed.Position
	anchorHash := heads.Observed.Hash
	taggedAnchor := true
	if heads.Safe != nil {
		anchorPosition = heads.Safe.Position
		anchorHash = heads.Safe.Hash
	}
	if heads.Finalized != nil {
		anchorPosition = heads.Finalized.Position
		anchorHash = heads.Finalized.Hash
	}
	if heads.Safe == nil && heads.Finalized == nil {
		// An observed-only head is provisional: anchoring there turns a bootstrap fork into an
		// unrecoverable gap, so start behind the reorg window.
		taggedAnchor = false
		if anchorPosition > s.config.MaxReorgDepth {
			anchorPosition -= s.config.MaxReorgDepth
		} else {
			anchorPosition = 0
		}
	}
	header, err := s.source.Header(ctx, anchorPosition)
	if err != nil {
		return preparedProvision{}, fmt.Errorf("read bootstrap anchor header %d: %w", anchorPosition, err)
	}
	if header.Position != anchorPosition || (taggedAnchor && header.Hash != anchorHash) {
		return preparedProvision{}, fmt.Errorf("%w: bootstrap anchor hash differs from tagged head", ErrInvalidConfiguration)
	}
	position, err := persistentPosition(anchorPosition)
	if err != nil || position == math.MaxInt64 {
		return preparedProvision{}, fmt.Errorf("%w: bootstrap anchor position cannot advance", ErrInvalidConfiguration)
	}
	return preparedProvision{
		index: index, identity: s.provisionIdentity(), heads: heads, position: position, anchor: header,
	}, nil
}

func (p preparedProvision) persist(tx *gorm.DB) (Result, error) {
	identity := p.identity
	var checkpoint models.ChainSyncCheckpoint
	load := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("blockchain_id = ? AND stream = ?", identity.blockchainID, identity.stream).
		First(&checkpoint)
	if load.Error == nil {
		if p.existingCheckpoint == nil {
			return Result{}, fmt.Errorf("%w: %w", ErrInvalidConfiguration, checkpointMoved("appeared"))
		}
		if checkpoint.ID != p.existingCheckpoint.id || checkpoint.Version != p.existingCheckpoint.version ||
			checkpoint.NextPosition != p.existingCheckpoint.nextPosition {
			return Result{}, fmt.Errorf("%w: %w", ErrInvalidConfiguration, checkpointMoved("changed"))
		}
		if err := validateExistingProvisionedCheckpoint(tx, identity, checkpoint); err != nil {
			return Result{}, err
		}
		return provisionResult(checkpoint), nil
	}
	if !errors.Is(load.Error, gorm.ErrRecordNotFound) {
		return Result{}, fmt.Errorf("load canonical checkpoint: %w", load.Error)
	}
	if p.existingCheckpoint != nil {
		return Result{}, fmt.Errorf("%w: checkpoint disappeared after node preflight", ErrInvalidConfiguration)
	}

	revision, err := lockProvisionAllowlist(tx, identity)
	if err != nil {
		return Result{}, err
	}
	block, err := ensureCanonicalBlock(
		tx, identity.blockchainID, identity.stream, p.anchor, true)
	if err != nil {
		return Result{}, err
	}
	observedPosition, safePosition, finalizedPosition, err := headPositions(p.heads)
	if err != nil {
		return Result{}, err
	}
	lag := observedPosition - p.position
	checkpoint = models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: identity.blockchainID, Stream: identity.stream,
		NextPosition: p.position + 1, LastBlockID: &block.ID, LastBlockHash: block.BlockHash,
		AllowlistRevision: revision, Version: 1,
		ObservedPosition: &observedPosition, ObservedHash: cloneString(&p.heads.Observed.Hash),
		SafePosition: safePosition, SafeHash: headHash(p.heads.Safe),
		FinalizedPosition: finalizedPosition, FinalizedHash: headHash(p.heads.Finalized),
		ScannerStale: false, ScannerLag: &lag,
	}
	if err := tx.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, safe_position, safe_hash,
			finalized_position, finalized_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?,
			CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, false, ?,
			CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`, checkpoint.ID, checkpoint.BlockchainID, checkpoint.Stream,
		checkpoint.NextPosition, checkpoint.LastBlockID, checkpoint.LastBlockHash,
		checkpoint.AllowlistRevision, checkpoint.ObservedPosition, checkpoint.ObservedHash,
		checkpoint.SafePosition, checkpoint.SafeHash, checkpoint.FinalizedPosition,
		checkpoint.FinalizedHash, checkpoint.ScannerLag).Error; err != nil {
		return Result{}, err
	}
	return provisionResult(checkpoint), nil
}

// Under admission's network lock: an admission committed first is read here, a later one adopts this checkpoint.
func lockProvisionAllowlist(tx *gorm.DB, identity provisionIdentity) (int64, error) {
	if err := tx.Exec(`SELECT 1 FROM blockchains WHERE id = ? FOR NO KEY UPDATE`, identity.blockchainID).Error; err != nil {
		return 0, fmt.Errorf("lock the network against admission: %w", err)
	}
	var newest int64
	if err := tx.Raw(`SELECT COALESCE(max(revision), 0) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		identity.blockchainID).Scan(&newest).Error; err != nil {
		return 0, fmt.Errorf("read the newest allowlist revision: %w", err)
	}
	if newest < identity.allowlistRevision {
		return 0, fmt.Errorf("%w: allowlist revision %d is missing", ErrInvalidConfiguration, identity.allowlistRevision)
	}
	return newest, nil
}

// Stored state only: a node disagreeing with it is the scanner's to resolve, as under a running process.
// A halted checkpoint is kept too: the scanner refuses to claim it until an operator clears the halt.
func validateExistingProvisionedCheckpoint(
	tx *gorm.DB,
	identity provisionIdentity,
	checkpoint models.ChainSyncCheckpoint,
) error {
	// An admission since this process loaded its assets moved the checkpoint on: the first claim adopts it.
	if checkpoint.AllowlistRevision < identity.allowlistRevision ||
		checkpoint.AllowlistRevision > identity.allowlistRevision && !identity.canAdopt {
		return fmt.Errorf("%w: checkpoint allowlist revision is %d, configured %d", ErrInvalidConfiguration, checkpoint.AllowlistRevision, identity.allowlistRevision)
	}
	// A named halt keeps the head the node had when it stopped, which a reset node leaves under the anchor.
	halted := checkpoint.HaltedAt != nil && checkpoint.HaltReason != nil && strings.TrimSpace(*checkpoint.HaltReason) != ""
	// No scanner_lag: a reorg fence or a halt clears it, and only the scanner's next step sets it again.
	if checkpoint.ID == uuid.Nil || checkpoint.BlockchainID != identity.blockchainID || checkpoint.Stream != identity.stream ||
		checkpoint.NextPosition <= 0 || checkpoint.LastBlockID == nil || *checkpoint.LastBlockID == uuid.Nil ||
		checkpoint.LastBlockHash == nil || strings.TrimSpace(*checkpoint.LastBlockHash) == "" || checkpoint.Version <= 0 ||
		checkpoint.ObservedPosition == nil || (*checkpoint.ObservedPosition < checkpoint.NextPosition-1 && !halted) ||
		checkpoint.ObservedHash == nil || strings.TrimSpace(*checkpoint.ObservedHash) == "" ||
		checkpoint.NodeHeadsObservedAt == nil || checkpoint.NodeHeadsObservedAt.IsZero() ||
		checkpoint.LastSuccessfulScanAt == nil || checkpoint.LastSuccessfulScanAt.IsZero() {
		return fmt.Errorf("%w: existing checkpoint has no valid H/H+1 anchor", ErrInvalidConfiguration)
	}

	var block models.ChainBlock
	load := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Where("id = ? AND blockchain_id = ?", *checkpoint.LastBlockID, identity.blockchainID).
		First(&block)
	if load.Error != nil {
		return fmt.Errorf("%w: load existing checkpoint anchor: %v", ErrInvalidConfiguration, load.Error)
	}
	// At or below next_position-1: the positions above it may be empty slots the scanner stepped past.
	if block.ID != *checkpoint.LastBlockID || block.BlockchainID != identity.blockchainID ||
		block.Position >= checkpoint.NextPosition || block.BlockHash == nil || *block.BlockHash != *checkpoint.LastBlockHash ||
		block.ParentHash == nil || block.BlockTime == nil || block.Status != models.ChainBlockStatusCanonical {
		return fmt.Errorf("%w: existing checkpoint anchor block is missing, noncanonical, or inconsistent", ErrInvalidConfiguration)
	}
	return nil
}

func provisionResult(checkpoint models.ChainSyncCheckpoint) Result {
	boundary := checkpoint.NextPosition - 1
	return Result{Outcome: OutcomeProvisioned, Position: &boundary, NextPosition: checkpoint.NextPosition}
}
