package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ExistingWalletEnrollmentResult reports durable wallet enrollments and the
// number still eligible after this bounded pass. Remaining can include rows
// currently locked by another replica; a later pass will re-evaluate them.
type ExistingWalletEnrollmentResult struct {
	Processed int
	Remaining int64
}

type existingActiveWallet struct {
	ID                   uuid.UUID `gorm:"column:id"`
	ProjectID            uuid.UUID `gorm:"column:project_id"`
	BlockchainID         uuid.UUID `gorm:"column:blockchain_id"`
	WalletID             uuid.UUID `gorm:"column:wallet_id"`
	ExternalID           string    `gorm:"column:external_id"`
	RequestedAddressType string    `gorm:"column:requested_address_type"`
	ActualAddressType    string    `gorm:"column:actual_address_type"`
	Address              string    `gorm:"column:address"`
	RoutingTag           *int64    `gorm:"column:routing_tag"`
	AttemptCount         int       `gorm:"column:attempt_count"`
	MaxAttempts          int       `gorm:"column:max_attempts"`
	CreatedAt            time.Time `gorm:"column:created_at"`
}

// EnqueueExistingWallets enrolls at most limit pre-cutover active wallets into
// canonical history. Each wallet commits in its own transaction, so one bad
// checkpoint cannot roll back an earlier wallet and callers can bounded-drain
// using Remaining.
func (e *ActivationEnqueuer) EnqueueExistingWallets(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	limit int,
) (ExistingWalletEnrollmentResult, error) {
	networks, err := e.validateExistingWalletEnrollment(ctx, db, blockchainIDs, limit)
	if err != nil {
		return ExistingWalletEnrollmentResult{}, err
	}

	result := ExistingWalletEnrollmentResult{}
	for result.Processed < limit {
		enrolled, enqueueErr := e.enqueueNextExistingWallet(ctx, db, networks)
		if enqueueErr != nil {
			result.Remaining, err = countExistingWalletEnrollment(ctx, db, networks)
			if err != nil {
				return result, errors.Join(enqueueErr, err)
			}
			return result, enqueueErr
		}
		if !enrolled {
			break
		}
		result.Processed++
	}

	result.Remaining, err = countExistingWalletEnrollment(ctx, db, networks)
	if err != nil {
		return result, err
	}
	return result, nil
}

func (e *ActivationEnqueuer) validateExistingWalletEnrollment(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	limit int,
) ([]uuid.UUID, error) {
	if ctx == nil {
		return nil, errors.New("existing wallet history enrollment requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e == nil || db == nil {
		return nil, errors.New("existing wallet history enrollment is not initialized")
	}
	if limit <= 0 {
		return nil, errors.New("existing wallet history enrollment limit must be positive")
	}
	if len(blockchainIDs) == 0 {
		return nil, errors.New("existing wallet history enrollment requires at least one blockchain")
	}

	networks := make([]uuid.UUID, 0, len(blockchainIDs))
	seen := make(map[uuid.UUID]struct{}, len(blockchainIDs))
	for _, blockchainID := range blockchainIDs {
		if blockchainID == uuid.Nil {
			return nil, errors.New("existing wallet history enrollment blockchain ID is required")
		}
		if _, configured := e.plans[blockchainID]; !configured {
			return nil, fmt.Errorf("existing wallet history enrollment has no plan for blockchain %s", blockchainID)
		}
		if _, duplicate := seen[blockchainID]; duplicate {
			continue
		}
		seen[blockchainID] = struct{}{}
		networks = append(networks, blockchainID)
	}
	return networks, nil
}

func (e *ActivationEnqueuer) enqueueNextExistingWallet(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
) (bool, error) {
	var enrolled bool
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var wallet existingActiveWallet
		selected := tx.Raw(`
			SELECT wallet.id, wallet.project_id, wallet.blockchain_id,
			       wallet.wallet_id, wallet.external_id,
			       wallet.requested_address_type, wallet.actual_address_type,
			       wallet.address, wallet.routing_tag, wallet.attempt_count,
			       wallet.max_attempts, wallet.created_at
			FROM deposit_wallets AS wallet
			WHERE wallet.blockchain_id IN ?
			  AND wallet.status = 'active'
			  AND wallet.history_sync_status = 'pending'
			  AND NOT EXISTS (
			      SELECT 1
			      FROM history_backfill_jobs AS history
			      WHERE history.deposit_wallet_id = wallet.id
			        AND history.job_protocol = 1
			        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
			  )
			ORDER BY wallet.created_at, wallet.id
			FOR UPDATE OF wallet SKIP LOCKED
			LIMIT 1
		`, blockchainIDs).Scan(&wallet)
		if selected.Error != nil {
			return fmt.Errorf("lock existing deposit wallet for history enrollment: %w", selected.Error)
		}
		if selected.RowsAffected == 0 || wallet.ID == uuid.Nil {
			return nil
		}

		// Recheck the durable fence while holding the wallet lock. All cutover
		// replicas use this lock; the stream-generation uniqueness constraints
		// remain the final defense against any non-cooperating writer.
		//
		// TERMINAL jobs are deliberately not a fence. A wallet whose history
		// failed is put back to 'pending' only by an audited operator action
		// (internal/ops history-resume), and that action is worthless if the row
		// it unblocks is then skipped forever because a dead job exists. The
		// wallet's own history_sync_status is the gate; a terminal job is history,
		// not work in flight.
		var canonicalJobExists bool
		if err := tx.Raw(`
			SELECT EXISTS (
				SELECT 1 FROM history_backfill_jobs
				WHERE deposit_wallet_id = ? AND job_protocol = 1
				  AND status NOT IN ('completed', 'failed', 'dead', 'cancelled')
			)
		`, wallet.ID).Scan(&canonicalJobExists).Error; err != nil {
			return fmt.Errorf("recheck existing wallet history enrollment: %w", err)
		}
		if canonicalJobExists {
			return nil
		}

		if wallet.ProjectID == uuid.Nil || wallet.BlockchainID == uuid.Nil ||
			wallet.WalletID == uuid.Nil || wallet.WalletID != wallet.ID ||
			strings.TrimSpace(wallet.Address) == "" ||
			strings.TrimSpace(wallet.ActualAddressType) == "" {
			return errors.New("active deposit wallet has invalid immutable allocation identity")
		}

		job := walletallocation.Job{
			ID: wallet.ID, ProjectID: wallet.ProjectID, BlockchainID: wallet.BlockchainID,
			ExternalID: wallet.ExternalID, RequestedAddressType: wallet.RequestedAddressType,
			AttemptCount: wallet.AttemptCount, MaxAttempts: wallet.MaxAttempts,
			CreatedAt: wallet.CreatedAt,
		}
		allocation := walletallocation.Allocation{
			WalletID: wallet.WalletID, Address: wallet.Address,
			ActualAddressType: wallet.ActualAddressType, RoutingTag: wallet.RoutingTag,
		}
		if err := e.WalletActivated(ctx, tx, job, allocation, time.Time{}); err != nil {
			return fmt.Errorf("enroll existing deposit wallet %s in history: %w", wallet.ID, err)
		}
		enrolled = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return enrolled, nil
}

func countExistingWalletEnrollment(ctx context.Context, db *gorm.DB, blockchainIDs []uuid.UUID) (int64, error) {
	var remaining int64
	result := db.WithContext(ctx).Raw(`
		SELECT COUNT(*)
		FROM deposit_wallets AS wallet
		WHERE wallet.blockchain_id IN ?
		  AND wallet.status = 'active'
		  AND wallet.history_sync_status = 'pending'
		  AND NOT EXISTS (
		      SELECT 1
		      FROM history_backfill_jobs AS history
		      WHERE history.deposit_wallet_id = wallet.id
		        AND history.job_protocol = 1
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
	`, blockchainIDs).Scan(&remaining)
	if result.Error != nil {
		return 0, fmt.Errorf("count remaining existing wallet history enrollment: %w", result.Error)
	}
	return remaining, nil
}
