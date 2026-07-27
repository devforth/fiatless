package walletallocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store interface {
	Claim(context.Context, string, []uuid.UUID, time.Duration) (*Job, error)
	Heartbeat(context.Context, Job, time.Duration) error
	Complete(context.Context, Job, Allocation) error
	Retry(context.Context, Job, SafeError, time.Duration) error
	Fail(context.Context, Job, SafeError) error
	FinalizeExhausted(context.Context, []uuid.UUID) (bool, error)
}

type SQLStore struct {
	db             *gorm.DB
	activationHook ActivationHook
}

// ActivationHook extends the allocation transaction without weakening its
// lease fence. The canonical history enqueuer uses it to lock the live scanner
// checkpoint, freeze H, and insert H-bounded jobs before the wallet becomes
// visible to another transaction.
type ActivationHook interface {
	WalletActivated(context.Context, *gorm.DB, Job, Allocation, time.Time) error
}

func NewSQLStore(db *gorm.DB, hooks ...ActivationHook) (*SQLStore, error) {
	if db == nil {
		return nil, errors.New("deposit wallet allocation database is required")
	}
	if len(hooks) > 1 {
		return nil, errors.New("deposit wallet allocation accepts at most one activation hook")
	}
	var hook ActivationHook
	if len(hooks) == 1 {
		if hooks[0] == nil {
			return nil, errors.New("deposit wallet activation hook cannot be nil")
		}
		hook = hooks[0]
	}
	return &SQLStore{db: db, activationHook: hook}, nil
}

type claimedJobRow struct {
	ID                   uuid.UUID `gorm:"column:id"`
	ProjectID            uuid.UUID `gorm:"column:project_id"`
	BlockchainID         uuid.UUID `gorm:"column:blockchain_id"`
	ExternalID           string    `gorm:"column:external_id"`
	RequestedAddressType string    `gorm:"column:requested_address_type"`
	AttemptCount         int       `gorm:"column:attempt_count"`
	MaxAttempts          int       `gorm:"column:max_attempts"`
	LeaseOwner           string    `gorm:"column:lease_owner"`
	LeaseExpiresAt       time.Time `gorm:"column:lease_expires_at"`
	CreatedAt            time.Time `gorm:"column:created_at"`
}

func (r *SQLStore) Claim(ctx context.Context, owner string, enabledNetworkIDs []uuid.UUID, leaseDuration time.Duration) (*Job, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" || len(owner) > 255 || leaseDuration <= 0 {
		return nil, errors.New("invalid deposit wallet lease claim")
	}
	if len(enabledNetworkIDs) == 0 {
		return nil, ErrNoJob
	}
	var claimed claimedJobRow
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		expiresAt := databaseTime(now.Add(leaseDuration))
		result := tx.Raw(`
			WITH candidate AS (
				SELECT wallet.id
				FROM deposit_wallets AS wallet
				WHERE wallet.blockchain_id IN ?
				  AND wallet.attempt_count < wallet.max_attempts
				  AND (
					(wallet.status = 'queued' AND wallet.next_attempt_at <= ?)
					OR
					(wallet.status = 'allocating' AND wallet.lease_expires_at <= ?)
				  )
				ORDER BY COALESCE(wallet.next_attempt_at, wallet.lease_expires_at), wallet.created_at, wallet.id
				FOR UPDATE OF wallet SKIP LOCKED
				LIMIT 1
			)
			UPDATE deposit_wallets AS wallet
			SET status = 'allocating',
				attempt_count = wallet.attempt_count + 1,
				next_attempt_at = NULL,
				last_attempt_at = ?,
				lease_owner = ?,
				lease_acquired_at = ?,
				lease_expires_at = ?,
				updated_at = ?
			FROM candidate
			WHERE wallet.id = candidate.id
			RETURNING wallet.id, wallet.project_id, wallet.blockchain_id,
				wallet.external_id, wallet.requested_address_type,
				wallet.attempt_count, wallet.max_attempts, wallet.lease_owner,
				wallet.lease_expires_at, wallet.created_at
		`, enabledNetworkIDs, now, now, now, owner, now, expiresAt, now).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected == 0 || claimed.ID == uuid.Nil {
			return ErrNoJob
		}
		job := claimed.job()
		return appendTransitionEvent(tx, job, "wallet.allocation.started", fmt.Sprintf("attempt:%d", job.AttemptCount), "allocating", now)
	})
	if err != nil {
		return nil, err
	}
	job := claimed.job()
	return &job, nil
}

func (r *SQLStore) Heartbeat(ctx context.Context, job Job, leaseDuration time.Duration) error {
	if err := validateLease(job); err != nil {
		return err
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		expiresAt := databaseTime(now.Add(leaseDuration))
		result := tx.Exec(`
			UPDATE deposit_wallets
			SET lease_expires_at = ?, updated_at = ?
			WHERE id = ? AND status = 'allocating' AND lease_owner = ?
			  AND attempt_count = ? AND lease_expires_at > clock_timestamp()
		`, expiresAt, now, job.ID, job.LeaseOwner, job.AttemptCount)
		if result.Error != nil {
			return fmt.Errorf("heartbeat deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (r *SQLStore) Complete(ctx context.Context, job Job, allocation Allocation) error {
	if err := validateLease(job); err != nil {
		return err
	}
	allocation.Address = strings.TrimSpace(allocation.Address)
	allocation.ActualAddressType = strings.TrimSpace(allocation.ActualAddressType)
	if allocation.WalletID != job.ID || allocation.Address == "" || allocation.ActualAddressType == "" {
		return ErrInvalidAllocation
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validateRequestedAssetsForActivation(tx, job.ID, job.BlockchainID); err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE deposit_wallets
			SET wallet_id = ?, address = ?, actual_address_type = ?, routing_tag = ?,
				status = 'active', next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				failure_code = NULL, failure_message = NULL, failure_retryable = NULL,
				completed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'allocating' AND lease_owner = ?
			  AND attempt_count = ? AND lease_expires_at > clock_timestamp()
		`, allocation.WalletID, allocation.Address, allocation.ActualAddressType, allocation.RoutingTag,
			now, now, job.ID, job.LeaseOwner, job.AttemptCount)
		if result.Error != nil {
			return fmt.Errorf("complete deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			matches, err := activeAllocationMatches(tx, job.ID, allocation)
			if err != nil {
				return err
			}
			if matches {
				return nil
			}
			return ErrLeaseLost
		}
		if r.activationHook != nil {
			if err := r.activationHook.WalletActivated(ctx, tx, job, allocation, now); err != nil {
				return fmt.Errorf("run deposit wallet activation hook: %w", err)
			}
		}
		return appendTransitionEvent(tx, job, "wallet.activated", "terminal", "active", now)
	})
}

func (r *SQLStore) Retry(ctx context.Context, job Job, failure SafeError, delay time.Duration) error {
	if err := validateLease(job); err != nil {
		return err
	}
	failure = normalizeFailure(&failure)
	if !failure.Retryable || job.AttemptCount >= job.MaxAttempts {
		return errors.New("retry requires a retryable failure with attempts remaining")
	}
	if delay <= 0 {
		return errors.New("retry delay must be positive")
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		nextAttemptAt := databaseTime(now.Add(delay))
		result := tx.Exec(`
			UPDATE deposit_wallets
			SET status = 'queued', next_attempt_at = ?,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = ?, last_error_at = ?, updated_at = ?
			WHERE id = ? AND status = 'allocating' AND lease_owner = ?
			  AND attempt_count = ? AND lease_expires_at > clock_timestamp()
		`, nextAttemptAt, internalFailureText(failure), now, now,
			job.ID, job.LeaseOwner, job.AttemptCount)
		if result.Error != nil {
			return fmt.Errorf("retry deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return appendTransitionEvent(tx, job, "wallet.allocation.retry_scheduled", fmt.Sprintf("attempt:%d", job.AttemptCount), "queued", now)
	})
}

func (r *SQLStore) Fail(ctx context.Context, job Job, failure SafeError) error {
	if err := validateLease(job); err != nil {
		return err
	}
	failure = normalizeFailure(&failure)
	return r.failLeased(ctx, job, failure)
}

func (r *SQLStore) failLeased(ctx context.Context, job Job, failure SafeError) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE deposit_wallets
			SET status = 'failed', next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = ?, last_error_at = ?,
				failure_code = ?, failure_message = ?, failure_retryable = ?,
				completed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'allocating' AND lease_owner = ?
			  AND attempt_count = ? AND lease_expires_at > clock_timestamp()
		`, internalFailureText(failure), now,
			failure.Code, failure.PublicMessage, false, now, now,
			job.ID, job.LeaseOwner, job.AttemptCount)
		if result.Error != nil {
			return fmt.Errorf("fail deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return appendTransitionEvent(tx, job, "wallet.allocation.failed", "terminal", "failed", now)
	})
}

// FinalizeExhausted recovers an expired final-attempt lease (or any malformed
// ready row already at its limit) without executing an extra allocation. It is
// run before every normal claim and uses the same SKIP LOCKED discipline.
func (r *SQLStore) FinalizeExhausted(ctx context.Context, enabledNetworkIDs []uuid.UUID) (bool, error) {
	if len(enabledNetworkIDs) == 0 {
		return false, nil
	}
	failure := SafeError{
		Code: "wallet_allocation_attempts_exhausted", PublicMessage: "Wallet allocation could not be completed.",
		Retryable: false,
	}
	var exhausted claimedJobRow
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := currentDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Raw(`
			WITH candidate AS (
				SELECT wallet.id
				FROM deposit_wallets AS wallet
				WHERE wallet.blockchain_id IN ?
				  AND wallet.attempt_count >= wallet.max_attempts
				  AND (
					(wallet.status = 'queued' AND wallet.next_attempt_at <= ?)
					OR
					(wallet.status = 'allocating' AND wallet.lease_expires_at <= ?)
				  )
				ORDER BY COALESCE(wallet.next_attempt_at, wallet.lease_expires_at), wallet.created_at, wallet.id
				FOR UPDATE OF wallet SKIP LOCKED
				LIMIT 1
			)
			UPDATE deposit_wallets AS wallet
			SET status = 'failed', next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = ?, last_error_at = ?,
				failure_code = ?, failure_message = ?, failure_retryable = false,
				completed_at = ?, updated_at = ?
			FROM candidate
			WHERE wallet.id = candidate.id
			RETURNING wallet.id, wallet.project_id, wallet.blockchain_id,
				wallet.external_id, wallet.requested_address_type,
				wallet.attempt_count, wallet.max_attempts, ''::text AS lease_owner,
				?::timestamptz AS lease_expires_at, wallet.created_at
		`, enabledNetworkIDs, now, now, internalFailureText(failure), now,
			failure.Code, failure.PublicMessage, now, now, now).Scan(&exhausted)
		if result.Error != nil {
			return fmt.Errorf("finalize exhausted deposit wallet allocation: %w", result.Error)
		}
		if result.RowsAffected == 0 || exhausted.ID == uuid.Nil {
			return ErrNoJob
		}
		return appendTransitionEvent(tx, exhausted.job(), "wallet.allocation.failed", "terminal", "failed", now)
	})
	if errors.Is(err, ErrNoJob) {
		return false, nil
	}
	return exhausted.ID != uuid.Nil, err
}

func validateRequestedAssetsForActivation(tx *gorm.DB, walletID, blockchainID uuid.UUID) error {
	type requestedAsset struct {
		ChainAssetID      uuid.UUID `gorm:"column:chain_asset_id"`
		BlockchainID      uuid.UUID `gorm:"column:blockchain_id"`
		AllowlistRevision int64     `gorm:"column:allowlist_revision"`
	}
	var requested []requestedAsset
	if err := tx.Raw(`
		SELECT requested.chain_asset_id, requested.blockchain_id, requested.allowlist_revision
		FROM deposit_wallet_requested_assets AS requested
		WHERE requested.deposit_wallet_id = ?
		ORDER BY requested.chain_asset_id
		FOR SHARE OF requested
	`, walletID).Scan(&requested).Error; err != nil {
		return fmt.Errorf("lock requested deposit assets: %w", err)
	}
	if len(requested) == 0 {
		return nil
	}
	assetIDs := make([]uuid.UUID, 0, len(requested))
	for _, asset := range requested {
		if asset.BlockchainID != blockchainID {
			return requestedAssetUnavailable()
		}
		assetIDs = append(assetIDs, asset.ChainAssetID)
	}

	type currentAssetState struct {
		ChainAssetID      uuid.UUID `gorm:"column:chain_asset_id"`
		State             string    `gorm:"column:state"`
		DepositEnabled    bool      `gorm:"column:deposit_enabled"`
		AllowlistRevision int64     `gorm:"column:allowlist_revision"`
		Standard          string    `gorm:"column:standard"`
	}
	var current []currentAssetState
	if err := tx.Raw(`
		SELECT state.chain_asset_id, state.state, state.deposit_enabled,
			state.allowlist_revision, asset.standard
		FROM chain_asset_states AS state
		JOIN chain_assets AS asset
		  ON asset.id = state.chain_asset_id
		 AND asset.blockchain_id = state.blockchain_id
		WHERE state.blockchain_id = ? AND state.chain_asset_id IN ?
		ORDER BY state.chain_asset_id
		FOR SHARE OF state
	`, blockchainID, assetIDs).Scan(&current).Error; err != nil {
		return fmt.Errorf("lock current deposit asset states: %w", err)
	}
	if len(current) != len(requested) {
		return requestedAssetUnavailable()
	}
	byID := make(map[uuid.UUID]currentAssetState, len(current))
	for _, state := range current {
		byID[state.ChainAssetID] = state
	}
	for _, pinned := range requested {
		state, ok := byID[pinned.ChainAssetID]
		if !ok || state.State != "active" || !state.DepositEnabled {
			return requestedAssetUnavailable()
		}
		if state.AllowlistRevision != pinned.AllowlistRevision {
			return &SafeError{
				Code:          "requested_asset_revision_changed",
				PublicMessage: "A requested asset's allowlist revision changed before wallet activation.",
				Retryable:     true,
			}
		}
		switch state.Standard {
		case "native", "evm_erc20", "tron_trc20":
			// These standards receive deposits at the derived account address.
		default:
			return &SafeError{
				Code:          "asset_account_activation_required",
				PublicMessage: "One or more requested assets require account activation that is not available yet.",
				Retryable:     false,
			}
		}
	}
	return nil
}

func requestedAssetUnavailable() error {
	return &SafeError{
		Code:          "requested_asset_unavailable",
		PublicMessage: "One or more requested assets are not currently available for deposits.",
		Retryable:     true,
	}
}

func (row claimedJobRow) job() Job {
	return Job{
		ID: row.ID, ProjectID: row.ProjectID, BlockchainID: row.BlockchainID,
		ExternalID: row.ExternalID, RequestedAddressType: row.RequestedAddressType,
		AttemptCount: row.AttemptCount, MaxAttempts: row.MaxAttempts,
		LeaseOwner: row.LeaseOwner, LeaseExpiresAt: row.LeaseExpiresAt, CreatedAt: row.CreatedAt,
	}
}

func validateLease(job Job) error {
	if job.ID == uuid.Nil || job.ProjectID == uuid.Nil || job.BlockchainID == uuid.Nil ||
		strings.TrimSpace(job.LeaseOwner) == "" || job.AttemptCount <= 0 || job.MaxAttempts <= 0 {
		return errors.New("invalid deposit wallet lease")
	}
	return nil
}

func activeAllocationMatches(tx *gorm.DB, id uuid.UUID, allocation Allocation) (bool, error) {
	var count int64
	result := tx.Table("deposit_wallets").
		Where("id = ? AND status = 'active' AND wallet_id = ? AND address = ? AND actual_address_type = ? AND routing_tag IS NOT DISTINCT FROM ?",
			id, allocation.WalletID, allocation.Address, allocation.ActualAddressType, allocation.RoutingTag).
		Count(&count)
	if result.Error != nil {
		return false, fmt.Errorf("inspect completed deposit wallet allocation: %w", result.Error)
	}
	return count == 1, nil
}

func appendTransitionEvent(tx *gorm.DB, job Job, eventType, suffix, status string, occurredAt time.Time) error {
	payload, err := json.Marshal(map[string]any{
		"wallet_id": job.ID, "network_id": job.BlockchainID,
		"status": status, "attempt": job.AttemptCount,
	})
	if err != nil {
		return fmt.Errorf("marshal wallet allocation outbox event: %w", err)
	}
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &job.ProjectID,
		DeduplicationKey: "deposit_wallet:" + job.ID.String() + ":" + eventType + ":" + suffix,
		EventType:        eventType, AggregateType: "deposit_wallet", AggregateID: job.ID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payload),
		OccurredAt: occurredAt, AvailableAt: occurredAt, CreatedAt: occurredAt,
	}
	if err := tx.Omit(clause.Associations).Create(&event).Error; err != nil {
		return fmt.Errorf("append wallet allocation outbox event: %w", err)
	}
	return nil
}

func databaseTime(value time.Time) time.Time {
	return value.UTC().Truncate(time.Microsecond)
}

func currentDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read PostgreSQL clock: %w", err)
	}
	return databaseTime(now), nil
}
