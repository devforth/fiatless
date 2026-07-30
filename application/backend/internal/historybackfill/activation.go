package historybackfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const DefaultCheckpointMaximumAge = 2 * time.Minute

// StreamPlan selects the immutable requested-asset snapshots consumed by one
// provider stream. A stream with no matching requested assets is not created.
type StreamPlan struct {
	Provider       string
	Stream         string
	AssetStandards []models.AssetStandard
}

// ActivationPlan is one concrete network's no-gap handoff contract. The live
// checkpoint is locked in the wallet-allocation transaction; history owns
// positions <= H and the node scanner sees the committed wallet from H+1.
type ActivationPlan struct {
	BlockchainID     uuid.UUID
	CheckpointStream string
	CheckpointMaxAge time.Duration
	MaxAttempts      int
	Streams          []StreamPlan
}

// ActivationEnqueuer is immutable after construction and implements
// walletallocation.ActivationHook.
type ActivationEnqueuer struct {
	plans map[uuid.UUID]activationPlan
}

type activationPlan struct {
	checkpointStream string
	checkpointMaxAge time.Duration
	maxAttempts      int
	streams          []activationStream
}

type activationStream struct {
	provider  string
	stream    string
	standards map[models.AssetStandard]struct{}
}

func NewActivationEnqueuer(plans ...ActivationPlan) (*ActivationEnqueuer, error) {
	enqueuer := &ActivationEnqueuer{plans: make(map[uuid.UUID]activationPlan, len(plans))}
	for _, configured := range plans {
		if configured.BlockchainID == uuid.Nil {
			return nil, errors.New("history activation plan blockchain id is required")
		}
		if _, exists := enqueuer.plans[configured.BlockchainID]; exists {
			return nil, fmt.Errorf("duplicate history activation plan for blockchain %s", configured.BlockchainID)
		}
		checkpointStream := strings.TrimSpace(configured.CheckpointStream)
		if checkpointStream == "" || checkpointStream != configured.CheckpointStream || len(checkpointStream) > 100 {
			return nil, errors.New("history activation checkpoint stream must be canonical")
		}
		maxAge := configured.CheckpointMaxAge
		if maxAge == 0 {
			maxAge = DefaultCheckpointMaximumAge
		}
		if maxAge <= 0 {
			return nil, errors.New("history activation checkpoint maximum age must be positive")
		}
		if configured.MaxAttempts <= 0 {
			return nil, errors.New("history activation max attempts must be positive")
		}
		if len(configured.Streams) == 0 {
			return nil, errors.New("history activation plan requires at least one stream")
		}

		plan := activationPlan{
			checkpointStream: checkpointStream,
			checkpointMaxAge: maxAge,
			maxAttempts:      configured.MaxAttempts,
			streams:          make([]activationStream, 0, len(configured.Streams)),
		}
		seenStreams := make(map[string]struct{}, len(configured.Streams))
		for _, configuredStream := range configured.Streams {
			key := AdapterKey{
				BlockchainID: configured.BlockchainID,
				Provider:     configuredStream.Provider,
				Stream:       configuredStream.Stream,
			}
			if err := key.validate(); err != nil {
				return nil, err
			}
			streamKey := key.Provider + "\x00" + key.Stream
			if _, duplicate := seenStreams[streamKey]; duplicate {
				return nil, fmt.Errorf("duplicate history activation stream %s/%s", key.Provider, key.Stream)
			}
			seenStreams[streamKey] = struct{}{}
			if len(configuredStream.AssetStandards) == 0 {
				return nil, fmt.Errorf("history activation stream %s has no asset standards", key.Stream)
			}
			stream := activationStream{
				provider: key.Provider, stream: key.Stream,
				standards: make(map[models.AssetStandard]struct{}, len(configuredStream.AssetStandards)),
			}
			for _, standard := range configuredStream.AssetStandards {
				if !standard.Valid() || standard == models.AssetStandardLegacyContract {
					return nil, fmt.Errorf("history activation stream %s has unsupported asset standard %q", key.Stream, standard)
				}
				stream.standards[standard] = struct{}{}
			}
			plan.streams = append(plan.streams, stream)
		}
		enqueuer.plans[configured.BlockchainID] = plan
	}
	return enqueuer, nil
}

// EVMActivationPlan returns the bounded Etherscan V2 streams that have parity
// with the node-only live scanner. Internal native transfers are deliberately
// absent: RPCSource has no trace capability, so importing them historically
// would create a permanent history/live detection gap. Native and token jobs
// are created only when the wallet requested the corresponding standard.
func EVMActivationPlan(blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int) ActivationPlan {
	return ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []StreamPlan{
			{Provider: "etherscan_v2", Stream: "evm_txlist", AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
			{Provider: "etherscan_v2", Stream: "evm_tokentx", AssetStandards: []models.AssetStandard{models.AssetStandardEVMERC20}},
		},
	}
}

// TronActivationPlan enqueues Tron's single history stream.
//
// One stream, unlike EVM's two. Etherscan exposes native and token history as
// separate endpoints with separate shapes, so EVM walks them independently;
// Tron's adapter imports whole blocks from the node, and a decoded block yields
// both TRX and TRC-20 at once. Splitting it would import every block twice.
//
// Both standards are therefore listed on the one stream, which is what makes
// history_backfill_job_assets freeze the TRC-20 contracts the adapter's token
// discovery walks.
func TronActivationPlan(blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int) ActivationPlan {
	return ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: "live:tron:canonical:v1",
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []StreamPlan{
			{
				Provider: "tronscan", Stream: "tron_history",
				AssetStandards: []models.AssetStandard{
					models.AssetStandardNative, models.AssetStandardTronTRC20,
				},
			},
		},
	}
}

type activationCheckpoint struct {
	ID                   uuid.UUID  `gorm:"column:id"`
	NextPosition         int64      `gorm:"column:next_position"`
	LastBlockHash        *string    `gorm:"column:last_block_hash"`
	AllowlistRevision    int64      `gorm:"column:allowlist_revision"`
	Version              int64      `gorm:"column:version"`
	ScannerStale         bool       `gorm:"column:scanner_stale"`
	LastSuccessfulScanAt *time.Time `gorm:"column:last_successful_scan_at"`
	HaltedAt             *time.Time `gorm:"column:halted_at"`
}

type activationAsset struct {
	ChainAssetID      uuid.UUID            `gorm:"column:chain_asset_id"`
	AllowlistRevision int64                `gorm:"column:allowlist_revision"`
	Standard          models.AssetStandard `gorm:"column:standard"`
}

// WalletActivated is the allocation hook: THIS deployment is activating the
// address right now, so the checkpoint position it observes is a trustworthy
// history floor.
//
// The enrollment pass reuses the same enqueue logic for a wallet whose address
// ALREADY existed, and for that wallet no such position exists. It calls
// enqueueHistory directly with trustedFloor=false rather than going through here,
// so the difference is stated at each call site instead of inferred inside.
func (e *ActivationEnqueuer) WalletActivated(
	ctx context.Context,
	tx *gorm.DB,
	allocationJob walletallocation.Job,
	allocation walletallocation.Allocation,
	_ time.Time,
) error {
	return e.enqueueHistory(ctx, tx, allocationJob, allocation, true)
}

// enqueueHistory freezes H and creates this wallet's history jobs.
//
// trustedFloor says whether the caller can vouch for the bottom of the range.
// Only allocation can: it is activating the address, so nothing on chain predates
// it. An enrolled wallet's floor is unknown, and recording one anyway would be
// inventing the evidence the adapters are about to rely on.
func (e *ActivationEnqueuer) enqueueHistory(
	ctx context.Context,
	tx *gorm.DB,
	allocationJob walletallocation.Job,
	allocation walletallocation.Allocation,
	trustedFloor bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e == nil || tx == nil {
		return errors.New("history activation enqueuer is not initialized")
	}
	plan, ok := e.plans[allocationJob.BlockchainID]
	if !ok {
		return &walletallocation.SafeError{
			Code: "history_plan_unavailable", PublicMessage: "Wallet history synchronization is not configured for this network.",
			Retryable: false,
		}
	}
	if allocationJob.ID == uuid.Nil || allocationJob.ProjectID == uuid.Nil ||
		allocation.WalletID != allocationJob.ID || strings.TrimSpace(allocation.Address) == "" {
		return errors.New("invalid activated wallet identity for history enqueue")
	}

	var checkpoint activationCheckpoint
	if err := tx.Raw(`
		SELECT id, next_position, last_block_hash, allowlist_revision, version,
			scanner_stale, last_successful_scan_at, halted_at
		FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?
		FOR UPDATE
	`, allocationJob.BlockchainID, plan.checkpointStream).Scan(&checkpoint).Error; err != nil {
		return fmt.Errorf("lock live checkpoint for wallet history: %w", err)
	}
	if checkpoint.ID == uuid.Nil || checkpoint.NextPosition <= 0 || checkpoint.LastBlockHash == nil ||
		strings.TrimSpace(*checkpoint.LastBlockHash) == "" || checkpoint.AllowlistRevision <= 0 ||
		checkpoint.ScannerStale || checkpoint.LastSuccessfulScanAt == nil || checkpoint.HaltedAt != nil {
		return historyCheckpointUnavailable()
	}
	capturedAt, err := historyDatabaseTime(tx)
	if err != nil {
		return err
	}
	age := capturedAt.Sub(checkpoint.LastSuccessfulScanAt.UTC())
	if age < -time.Second || age > plan.checkpointMaxAge {
		return historyCheckpointUnavailable()
	}

	var assets []activationAsset
	if err := tx.Raw(`
		SELECT requested.chain_asset_id, requested.allowlist_revision, asset.standard
		FROM deposit_wallet_requested_assets AS requested
		JOIN chain_assets AS asset
		  ON asset.id = requested.chain_asset_id
		 AND asset.blockchain_id = requested.blockchain_id
		WHERE requested.deposit_wallet_id = ? AND requested.blockchain_id = ?
		ORDER BY requested.chain_asset_id
		FOR SHARE OF requested, asset
	`, allocationJob.ID, allocationJob.BlockchainID).Scan(&assets).Error; err != nil {
		return fmt.Errorf("lock requested assets for history enqueue: %w", err)
	}
	if len(assets) == 0 {
		return &walletallocation.SafeError{
			Code: "history_assets_unavailable", PublicMessage: "No requested assets are available for wallet history synchronization.",
			Retryable: false,
		}
	}
	for _, asset := range assets {
		if asset.AllowlistRevision != checkpoint.AllowlistRevision {
			return &walletallocation.SafeError{
				Code:          "history_allowlist_not_scanner_ready",
				PublicMessage: "Wallet history is waiting for the live scanner to activate the requested asset revision.",
				Retryable:     true,
			}
		}
	}

	boundary, err := json.Marshal(map[string]any{
		"position": checkpoint.NextPosition - 1, "block_hash": *checkpoint.LastBlockHash,
		"checkpoint_id": checkpoint.ID, "checkpoint_version": checkpoint.Version,
		"checkpoint_stream": plan.checkpointStream,
	})
	if err != nil {
		return fmt.Errorf("marshal frozen wallet history boundary: %w", err)
	}

	// THE TRUSTWORTHY FLOOR, recorded in the same transaction that freezes H.
	//
	// This deployment is activating the address right now, at the position the
	// checkpoint stands at, so nothing on chain can predate it: the range below is
	// not "unsearched", it is empty by construction. That is what makes this floor
	// evidence rather than an assumption, and it is the distinction the adapters
	// rely on when they decide whether a provider's short page may be believed.
	//
	// A wallet enrolled because its address ALREADY existed gets no floor from this
	// path and none from anywhere else, so it stays NULL — the answer that refuses.
	if trustedFloor {
		// updated_at is left alone: deposit_wallets_check4 requires it to be at
		// least created_at, and this transaction has no business restating a row's
		// modification time to record a fact about the chain.
		if err := tx.Exec(`
			UPDATE deposit_wallets
			   SET history_floor_position = ?
			 WHERE id = ? AND history_floor_position IS NULL
		`, checkpoint.NextPosition-1, allocationJob.ID).Error; err != nil {
			return fmt.Errorf("record wallet history floor: %w", err)
		}
	}

	assigned := make(map[uuid.UUID]bool, len(assets))
	createdJobs := 0
	for _, stream := range plan.streams {
		selected := make([]activationAsset, 0, len(assets))
		for _, asset := range assets {
			if _, matches := stream.standards[asset.Standard]; matches {
				selected = append(selected, asset)
				assigned[asset.ChainAssetID] = true
			}
		}
		if len(selected) == 0 {
			continue
		}
		generation, err := nextHistoryGeneration(
			tx, allocationJob.ProjectID, allocation.WalletID, stream.provider, stream.stream)
		if err != nil {
			return err
		}
		jobID := uuid.New()
		depositWalletID := allocationJob.ID
		job := models.HistoryBackfillJob{
			ID: jobID, ProjectID: allocationJob.ProjectID, WalletID: allocation.WalletID,
			BlockchainID:    allocationJob.BlockchainID,
			JobProtocol:     models.HistoryBackfillJobProtocolCanonical,
			DepositWalletID: &depositWalletID,
			Provider:        stream.provider, Stream: stream.stream, Generation: generation,
			FrozenUpperBoundary: datatypes.JSON(boundary), BoundaryCapturedAt: &capturedAt,
			OpaqueCursor: datatypes.JSON([]byte(`{}`)), AllowlistRevision: checkpoint.AllowlistRevision,
			Status:      models.HistoryBackfillJobStatusPending,
			MaxAttempts: plan.maxAttempts, NextAttemptAt: &capturedAt,
			CreatedAt: capturedAt, UpdatedAt: capturedAt,
		}
		if err := tx.Omit(clause.Associations).Create(&job).Error; err != nil {
			return fmt.Errorf("enqueue wallet history stream %s: %w", stream.stream, err)
		}
		for _, asset := range selected {
			snapshot := models.HistoryBackfillJobAsset{
				HistoryBackfillJobID: jobID, DepositWalletID: allocationJob.ID,
				BlockchainID: allocationJob.BlockchainID, ChainAssetID: asset.ChainAssetID,
				AllowlistRevision: asset.AllowlistRevision, CreatedAt: capturedAt,
			}
			if err := tx.Omit(clause.Associations).Create(&snapshot).Error; err != nil {
				return fmt.Errorf("snapshot wallet history asset for %s: %w", stream.stream, err)
			}
		}
		historyJob := Job{
			ID: jobID, ProjectID: allocationJob.ProjectID,
			DepositWalletID: allocationJob.ID, WalletID: allocation.WalletID,
			BlockchainID: allocationJob.BlockchainID, Provider: stream.provider,
			Stream: stream.stream, Generation: generation, DeliveryCount: 0,
		}
		if err := appendHistoryEvent(tx, historyJob, "wallet.history_sync.queued",
			fmt.Sprintf("generation:%d", generation), "pending", capturedAt,
			map[string]any{"boundary_position": checkpoint.NextPosition - 1}); err != nil {
			return err
		}
		createdJobs++
	}
	for _, asset := range assets {
		if !assigned[asset.ChainAssetID] {
			return &walletallocation.SafeError{
				Code:          "history_asset_standard_unsupported",
				PublicMessage: "A requested asset is not supported by this network's history provider.",
				Retryable:     false,
			}
		}
	}
	if createdJobs == 0 {
		return errors.New("history activation produced no stream jobs")
	}
	return nil
}

// nextHistoryGeneration picks the generation this stream's new job takes.
//
// It is derived, not hard-coded at 1, because a terminal history job is
// immutable by trigger: `terminal history backfill jobs are immutable; create a
// new generation` is the schema's own instruction for what to do after a stream
// fails, and it is the ONLY forward path an operator has. A constant 1 made that
// instruction impossible to follow — the second insert collided with
// uq_history_backfill_job_generation and the wallet stayed failed forever.
//
// Racing writers are settled by that same unique constraint rather than by a
// lock here: two enqueues that pick the same number cannot both commit.
func nextHistoryGeneration(
	tx *gorm.DB, projectID, walletID uuid.UUID, provider, stream string,
) (int64, error) {
	var generation int64
	if err := tx.Raw(`
		SELECT COALESCE(MAX(generation), 0) + 1
		FROM history_backfill_jobs
		WHERE project_id = ? AND wallet_id = ? AND provider = ? AND stream = ?
	`, projectID, walletID, provider, stream).Scan(&generation).Error; err != nil {
		return 0, fmt.Errorf("read the next wallet history generation: %w", err)
	}
	if generation <= 0 {
		return 0, errors.New("wallet history generation is not positive")
	}
	return generation, nil
}

func historyCheckpointUnavailable() error {
	return &walletallocation.SafeError{
		Code:          "history_checkpoint_unavailable",
		PublicMessage: "Wallet activation is waiting for a healthy live scanner checkpoint.",
		Retryable:     true,
	}
}
