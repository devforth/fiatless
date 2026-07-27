package scan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// preparedProvision is deliberately free of the observation type. Bootstrap
// anchors carry no transactions — only a block identity — so multi-network
// provisioning can bundle scanners of different chains in one transaction.
type preparedProvision struct {
	index              int
	identity           provisionIdentity
	heads              Heads
	existingCheckpoint *preparedExistingCheckpoint
	anchor             BlockHeader
	position           int64
	finality           models.ChainFinality
}

// provisionIdentity is the non-generic view of a scanner that provisioning
// needs.
type provisionIdentity struct {
	db                *gorm.DB
	stream            string
	blockchainID      uuid.UUID
	allowlistRevision int64
}

// ProvisionScanner is implemented by every *Scanner[O]. Its methods are
// unexported so only a real scanner in this package can be provisioned.
type ProvisionScanner interface {
	provisionIdentity() provisionIdentity
	prepareProvision(ctx context.Context, index int) (preparedProvision, error)
}

func (s *Scanner[O]) provisionIdentity() provisionIdentity {
	identity := provisionIdentity{db: s.db, stream: s.config.Stream,
		blockchainID: s.config.BlockchainID, allowlistRevision: s.config.AllowlistRevision}
	if s.source == nil {
		identity.db = nil
	}
	return identity
}

type preparedExistingCheckpoint struct {
	id           uuid.UUID
	version      int64
	nextPosition int64
	header       BlockHeader
}

// ProvisionBoundary is the immutable H boundary that a scanner will persist
// if every admission gate succeeds. It is deliberately small so callers can
// preflight historical-provider coverage without receiving scanner or DB
// internals.
type ProvisionBoundary struct {
	BlockchainID      uuid.UUID
	Position          int64
	BlockHash         string
	AllowlistRevision int64
}

// ProvisionPreflight runs after every node boundary has been prepared and
// before the shared checkpoint transaction starts.
type ProvisionPreflight func(context.Context, []ProvisionBoundary) error

// ProvisionAll establishes every supplied scanner's H/H+1 handoff atomically.
// All node RPC observations are prepared before the shared PostgreSQL
// transaction begins. Results preserve scanner input order.
func ProvisionAll(ctx context.Context, scanners ...ProvisionScanner) ([]Result, error) {
	return provisionAll(ctx, nil, scanners...)
}

// ProvisionAllWithPreflight is ProvisionAll plus one all-network admission
// gate. A gate failure returns without starting the persistence transaction.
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

func provisionAll(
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
		prepared[index], err = scanner.prepareProvision(ctx, index)
		if err != nil {
			return nil, fmt.Errorf("prepare scanner %s: %w", scanner.provisionIdentity().blockchainID, err)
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
		// Acquire every network lock in deterministic order before mutating any
		// checkpoint. Concurrent overlapping bundles therefore cannot deadlock or
		// observe a partially established provisioning set.
		for _, provision := range ordered {
			lockKey := provision.identity.blockchainID.String() + ":" + provision.identity.stream
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", lockKey).Error; err != nil {
				return fmt.Errorf("lock checkpoint provisioning for %s: %w", provision.identity.blockchainID, err)
			}
		}
		for index := range ordered {
			result, err := ordered[index].persist(tx)
			if err != nil {
				return fmt.Errorf("persist scanner %s: %w", ordered[index].identity.blockchainID, err)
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
		position = p.existingCheckpoint.nextPosition - 1
		hash = p.existingCheckpoint.header.Hash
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
	heads, err := s.source.Heads(ctx)
	if err != nil {
		return preparedProvision{}, fmt.Errorf("read bootstrap heads: %w", err)
	}
	if err := validateHeads(heads); err != nil {
		return preparedProvision{}, err
	}
	var checkpoint struct {
		ID           uuid.UUID
		Version      int64
		NextPosition int64
	}
	load := s.db.WithContext(ctx).Raw(`
		SELECT id, version, next_position
		FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?
	`, s.config.BlockchainID, s.config.Stream).Scan(&checkpoint)
	if load.Error != nil {
		return preparedProvision{}, fmt.Errorf("preflight existing canonical checkpoint: %w", load.Error)
	}
	if load.RowsAffected == 1 {
		if checkpoint.ID == uuid.Nil || checkpoint.Version <= 0 || checkpoint.NextPosition <= 0 {
			return preparedProvision{}, fmt.Errorf("%w: existing checkpoint has no valid H/H+1 identity", ErrInvalidConfiguration)
		}
		header, headerErr := s.source.Header(ctx, uint64(checkpoint.NextPosition-1))
		if headerErr != nil {
			return preparedProvision{}, fmt.Errorf(
				"read existing checkpoint anchor header %d: %w", checkpoint.NextPosition-1, headerErr,
			)
		}
		return preparedProvision{
			index: index, identity: s.provisionIdentity(), heads: heads,
			existingCheckpoint: &preparedExistingCheckpoint{
				id: checkpoint.ID, version: checkpoint.Version,
				nextPosition: checkpoint.NextPosition, header: header,
			},
		}, nil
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
		// An observed-only head is intentionally provisional. Starting exactly
		// there would leave no stored H-1 ancestor and turn a one-block fork at
		// bootstrap into an unrecoverable canonical-chain gap. Begin behind the
		// configured accepted reorg window instead; the scanner then parses that
		// bounded live tail while public indexers remain limited to <= H.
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
		index: index, identity: s.provisionIdentity(), heads: heads, position: position,
		finality: finalityAt(heads, anchorPosition), anchor: header,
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
			return Result{}, fmt.Errorf("%w: checkpoint appeared after node preflight", ErrInvalidConfiguration)
		}
		if checkpoint.ID != p.existingCheckpoint.id || checkpoint.Version != p.existingCheckpoint.version ||
			checkpoint.NextPosition != p.existingCheckpoint.nextPosition {
			return Result{}, fmt.Errorf("%w: checkpoint changed after node preflight", ErrInvalidConfiguration)
		}
		if err := validateExistingProvisionedCheckpoint(
			tx, identity, checkpoint, p.heads, p.existingCheckpoint.header,
		); err != nil {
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

	if err := lockProvisionAllowlist(tx, identity); err != nil {
		return Result{}, err
	}
	block, err := ensureCanonicalBlock(
		tx, identity.blockchainID, identity.stream, p.anchor, p.finality, true)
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
		AllowlistRevision: identity.allowlistRevision, Version: 1,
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

func lockProvisionAllowlist(tx *gorm.DB, identity provisionIdentity) error {
	var revisionCount int64
	if err := tx.Raw(`
		SELECT count(*) FROM (
			SELECT 1
			  FROM asset_allowlist_revisions
			 WHERE blockchain_id = ?
			   AND revision = ?
			   AND activated_at <= CURRENT_TIMESTAMP
			   AND asset_count = jsonb_array_length(manifest)
			 FOR SHARE
		) AS locked_revision
	`, identity.blockchainID, identity.allowlistRevision).Scan(&revisionCount).Error; err != nil {
		return fmt.Errorf("lock canonical allowlist revision: %w", err)
	}
	if revisionCount != 1 {
		return fmt.Errorf("%w: immutable allowlist revision is missing or inactive", ErrInvalidConfiguration)
	}
	return nil
}

func validateExistingProvisionedCheckpoint(
	tx *gorm.DB,
	identity provisionIdentity,
	checkpoint models.ChainSyncCheckpoint,
	heads Heads,
	nodeAnchor BlockHeader,
) error {
	if checkpoint.HaltedAt != nil {
		return fmt.Errorf("%w: existing checkpoint for blockchain %s is halted", ErrHalted, identity.blockchainID)
	}
	if checkpoint.AllowlistRevision != identity.allowlistRevision {
		return fmt.Errorf("%w: checkpoint allowlist revision is %d, configured %d", ErrInvalidConfiguration, checkpoint.AllowlistRevision, identity.allowlistRevision)
	}
	if checkpoint.ID == uuid.Nil || checkpoint.BlockchainID != identity.blockchainID || checkpoint.Stream != identity.stream ||
		checkpoint.NextPosition <= 0 || checkpoint.LastBlockID == nil || *checkpoint.LastBlockID == uuid.Nil ||
		checkpoint.LastBlockHash == nil || strings.TrimSpace(*checkpoint.LastBlockHash) == "" || checkpoint.Version <= 0 ||
		checkpoint.ObservedPosition == nil || *checkpoint.ObservedPosition < checkpoint.NextPosition-1 ||
		checkpoint.ObservedHash == nil || strings.TrimSpace(*checkpoint.ObservedHash) == "" ||
		checkpoint.NodeHeadsObservedAt == nil || checkpoint.NodeHeadsObservedAt.IsZero() ||
		checkpoint.LastSuccessfulScanAt == nil || checkpoint.LastSuccessfulScanAt.IsZero() ||
		checkpoint.ScannerLag == nil || *checkpoint.ScannerLag < 0 {
		return fmt.Errorf("%w: existing checkpoint has no valid H/H+1 anchor", ErrInvalidConfiguration)
	}
	observedPosition, err := persistentPosition(heads.Observed.Position)
	if err != nil || observedPosition < checkpoint.NextPosition-1 {
		return fmt.Errorf("%w: node observed head is behind the existing checkpoint", ErrInvalidConfiguration)
	}
	if observedPosition == checkpoint.NextPosition-1 && heads.Observed.Hash != *checkpoint.LastBlockHash {
		return fmt.Errorf("%w: node observed hash differs from the existing checkpoint", ErrInvalidConfiguration)
	}
	if nodeAnchor.Position != uint64(checkpoint.NextPosition-1) || nodeAnchor.Hash != *checkpoint.LastBlockHash {
		return fmt.Errorf("%w: node anchor hash differs from the existing checkpoint", ErrInvalidConfiguration)
	}

	var block models.ChainBlock
	load := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Where("id = ? AND blockchain_id = ?", *checkpoint.LastBlockID, identity.blockchainID).
		First(&block)
	if load.Error != nil {
		return fmt.Errorf("%w: load existing checkpoint anchor: %v", ErrInvalidConfiguration, load.Error)
	}
	if block.ID != *checkpoint.LastBlockID || block.BlockchainID != identity.blockchainID ||
		block.Position != checkpoint.NextPosition-1 || block.BlockHash == nil || *block.BlockHash != *checkpoint.LastBlockHash ||
		block.ParentHash == nil || block.BlockTime == nil || block.Status != models.ChainBlockStatusCanonical || !block.Finality.Valid() {
		return fmt.Errorf("%w: existing checkpoint anchor block is missing, noncanonical, or inconsistent", ErrInvalidConfiguration)
	}
	return nil
}

func provisionResult(checkpoint models.ChainSyncCheckpoint) Result {
	boundary := checkpoint.NextPosition - 1
	return Result{Outcome: OutcomeProvisioned, Position: &boundary, NextPosition: checkpoint.NextPosition}
}
