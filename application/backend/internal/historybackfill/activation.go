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
	"gorm.io/gorm"
)

const DefaultCheckpointMaximumAge = 2 * time.Minute

type StreamPlan struct {
	Provider       string
	Stream         string
	AssetStandards []models.AssetStandard
}

type ActivationPlan struct {
	BlockchainID     uuid.UUID
	CheckpointStream string
	CheckpointMaxAge time.Duration
	MaxAttempts      int
	Streams          []StreamPlan
	// CertifiesPreexistingAddresses: the provider can prove a walk complete without a history floor.
	// Etherscan and unattested Solana RPC cannot tell "no older history" from "my index stops here".
	CertifiesPreexistingAddresses bool
}

type ActivationEnqueuer struct {
	plans map[uuid.UUID]activationPlan
}

type activationPlan struct {
	checkpointStream     string
	checkpointMaxAge     time.Duration
	maxAttempts          int
	streams              []activationStream
	certifiesPreexisting bool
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
			checkpointStream:     checkpointStream,
			checkpointMaxAge:     maxAge,
			maxAttempts:          configured.MaxAttempts,
			streams:              make([]activationStream, 0, len(configured.Streams)),
			certifiesPreexisting: configured.CertifiesPreexistingAddresses,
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

func EVMActivationPlan(blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int) ActivationPlan {
	return ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		CertifiesPreexistingAddresses: false,
		Streams: []StreamPlan{
			{Provider: "etherscan_v2", Stream: "evm_txlist", AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
			{Provider: "etherscan_v2", Stream: "evm_tokentx", AssetStandards: []models.AssetStandard{models.AssetStandardEVMERC20}},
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
	Listed            bool                 `gorm:"column:listed"`
}

func (e *ActivationEnqueuer) WalletActivated(
	ctx context.Context,
	tx *gorm.DB,
	allocationJob walletallocation.Job,
	allocation walletallocation.Allocation,
	_ time.Time,
) error {
	return e.enqueueHistory(ctx, tx, historyTarget{
		BlockchainID: allocationJob.BlockchainID, WalletID: allocation.WalletID,
		Address: allocation.Address, DepositWalletID: allocationJob.ID,
	}, true)
}

// The main wallet (treasury, DepositWalletID uuid.Nil) needs history too: it is mostly outbound,
// and a ledger missing its sends overstates its balance.
type historyTarget struct {
	BlockchainID    uuid.UUID
	WalletID        uuid.UUID
	Address         string
	DepositWalletID uuid.UUID
}

func (t historyTarget) isMainWallet() bool { return t.DepositWalletID == uuid.Nil }

func (t historyTarget) validate() error {
	if t.BlockchainID == uuid.Nil || t.WalletID == uuid.Nil || strings.TrimSpace(t.Address) == "" ||
		(!t.isMainWallet() && t.DepositWalletID != t.WalletID) {
		return errors.New("invalid activated wallet identity for history enqueue")
	}
	return nil
}

// Only allocation passes trustedFloor: nothing on chain can predate a freshly allocated address.
func (e *ActivationEnqueuer) enqueueHistory(
	ctx context.Context,
	tx *gorm.DB,
	target historyTarget,
	trustedFloor bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e == nil || tx == nil {
		return errors.New("history activation enqueuer is not initialized")
	}
	plan, ok := e.plans[target.BlockchainID]
	if !ok {
		return &walletallocation.SafeError{
			Code: "history_plan_unavailable", PublicMessage: "Wallet history synchronization is not configured for this network.",
			Retryable: false,
		}
	}
	if err := target.validate(); err != nil {
		return err
	}

	var checkpoint activationCheckpoint
	if err := tx.Raw(`
		SELECT id, next_position, last_block_hash, allowlist_revision, version,
			scanner_stale, last_successful_scan_at, halted_at
		FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?
		FOR UPDATE
	`, target.BlockchainID, plan.checkpointStream).Scan(&checkpoint).Error; err != nil {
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

	// The main wallet takes the whole manifest at the scanner's revision, so history and live agree.
	var assets []activationAsset
	var assetsErr error
	if target.isMainWallet() {
		assetsErr = tx.Raw(`
			SELECT asset.id AS chain_asset_id, revision.revision AS allowlist_revision, asset.standard
			FROM asset_allowlist_revisions AS revision
			CROSS JOIN LATERAL jsonb_array_elements(revision.manifest) AS item
			JOIN chain_assets AS asset
			  ON asset.id = (item->>'asset_id')::uuid
			 AND asset.blockchain_id = revision.blockchain_id
			WHERE revision.blockchain_id = ? AND revision.revision = ?
			ORDER BY asset.id
			FOR SHARE OF asset
		`, target.BlockchainID, checkpoint.AllowlistRevision).Scan(&assets).Error
	} else {
		assetsErr = tx.Raw(`
			SELECT requested.chain_asset_id, requested.allowlist_revision, asset.standard,
			       EXISTS (
			           SELECT 1
			             FROM asset_allowlist_revisions AS revision
			            CROSS JOIN LATERAL jsonb_array_elements(revision.manifest) AS item
			            WHERE revision.blockchain_id = requested.blockchain_id
			              AND revision.revision = ?
			              AND item->>'asset_id' = requested.chain_asset_id::text
			       ) AS listed
			FROM deposit_wallet_requested_assets AS requested
			JOIN chain_assets AS asset
			  ON asset.id = requested.chain_asset_id
			 AND asset.blockchain_id = requested.blockchain_id
			WHERE requested.deposit_wallet_id = ? AND requested.blockchain_id = ?
			ORDER BY requested.chain_asset_id
			FOR SHARE OF requested, asset
		`, checkpoint.AllowlistRevision, target.DepositWalletID, target.BlockchainID).Scan(&assets).Error
	}
	if assetsErr != nil {
		return fmt.Errorf("lock assets for history enqueue: %w", assetsErr)
	}
	if len(assets) == 0 {
		return &walletallocation.SafeError{
			Code: "history_assets_unavailable", PublicMessage: "No requested assets are available for wallet history synchronization.",
			Retryable: false,
		}
	}
	// Requested assets stay pinned at the wallet's creation revision; the job walks at the scanner's.
	for _, asset := range assets {
		if asset.AllowlistRevision > checkpoint.AllowlistRevision {
			return &walletallocation.SafeError{
				Code:          "history_allowlist_not_scanner_ready",
				PublicMessage: "Wallet history is waiting for the live scanner to activate the requested asset revision.",
				Retryable:     true,
			}
		}
		if asset.AllowlistRevision < checkpoint.AllowlistRevision && !asset.Listed {
			return &walletallocation.SafeError{
				Code:          "history_asset_not_in_manifest",
				PublicMessage: "A requested asset is missing from the live scanner's asset allowlist.",
				Retryable:     false,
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

	// Only a freshly allocated address gets a floor; a pre-existing one stays NULL, and adapters that
	// cannot certify coverage without a floor refuse it.
	if trustedFloor && !target.isMainWallet() {
		if err := tx.Exec(`
			UPDATE deposit_wallets
			   SET history_floor_position = ?
			 WHERE id = ? AND history_floor_position IS NULL
		`, checkpoint.NextPosition-1, target.DepositWalletID).Error; err != nil {
			return fmt.Errorf("record wallet history floor: %w", err)
		}
	}

	var depositWalletID *uuid.UUID
	if !target.isMainWallet() {
		deposit := target.DepositWalletID
		depositWalletID = &deposit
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
			tx, target.WalletID, stream.provider, stream.stream)
		if err != nil {
			return err
		}
		jobID := uuid.New()
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id,
				provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
				opaque_cursor, allowlist_revision, status, attempt_count, delivery_count,
				max_attempts, next_attempt_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, '{}'::jsonb, ?, ?, 0, 0, ?, ?, ?, ?)
		`, jobID, target.WalletID, target.BlockchainID,
			models.HistoryBackfillJobProtocolCanonical, depositWalletID,
			stream.provider, stream.stream, generation, string(boundary), capturedAt,
			checkpoint.AllowlistRevision, models.HistoryBackfillJobStatusPending,
			plan.maxAttempts, capturedAt, capturedAt, capturedAt).Error; err != nil {
			return fmt.Errorf("enqueue wallet history stream %s: %w", stream.stream, err)
		}
		for _, asset := range selected {
			if err := tx.Exec(`
				INSERT INTO history_backfill_job_assets (
					history_backfill_job_id, deposit_wallet_id, blockchain_id,
					chain_asset_id, allowlist_revision, created_at
				) VALUES (?, ?, ?, ?, ?, ?)
			`, jobID, depositWalletID, target.BlockchainID, asset.ChainAssetID,
				asset.AllowlistRevision, capturedAt).Error; err != nil {
				return fmt.Errorf("snapshot wallet history asset for %s: %w", stream.stream, err)
			}
		}
		historyJob := Job{
			ID: jobID, DepositWalletID: target.DepositWalletID, WalletID: target.WalletID,
			BlockchainID: target.BlockchainID, Provider: stream.provider,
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

// Concurrent MAX+1 writers are settled by the unique generation indexes.
func nextHistoryGeneration(
	tx *gorm.DB, walletID uuid.UUID, provider, stream string,
) (int64, error) {
	var generation int64
	if err := tx.Raw(`
		SELECT COALESCE(MAX(generation), 0) + 1
		FROM history_backfill_jobs
		WHERE wallet_id = ? AND provider = ? AND stream = ?
	`, walletID, provider, stream).Scan(&generation).Error; err != nil {
		return 0, fmt.Errorf("read the next wallet history generation: %w", err)
	}
	if generation <= 0 {
		return 0, errors.New("wallet history generation is not positive")
	}
	return generation, nil
}

// A scanner that is behind is waited out, never charged: allocation and enrollment spend no attempt on it.
func historyCheckpointUnavailable() error {
	return &walletallocation.SafeError{
		Code:          "history_checkpoint_unavailable",
		PublicMessage: "Wallet activation is waiting for a healthy live scanner checkpoint.",
		Retryable:     true,
		BackPressure:  true,
	}
}
