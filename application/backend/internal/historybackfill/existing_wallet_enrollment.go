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

// DefaultEnrollmentMaxAttempts bounds how many times a transient enrollment
// failure may defer one wallet before it is failed and handed to an operator.
const DefaultEnrollmentMaxAttempts = 10

// ExistingWalletEnrollmentResult reports durable wallet enrollments and the
// number still eligible after this bounded pass. Remaining can include rows
// currently locked by another replica; a later pass will re-evaluate them.
//
// A wallet this pass could not enroll is deliberately not counted here. The
// count would be the third place that failure is reported and the least useful
// one: the durable record is on the wallet row, and the reason is in the
// returned error.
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

	// A wallet this pass already failed is excluded from its own remaining
	// selections. Without it the pass re-selects the same row immediately —
	// the durable ORDER BY only takes effect on the NEXT pass, because the
	// attempt counter it sorts by was written by the failure that just
	// happened.
	skip := make([]uuid.UUID, 0, limit)
	result := ExistingWalletEnrollmentResult{}
	var failures []error
	failed := 0
	for result.Processed+failed < limit {
		selected, enrolled, enqueueErr := e.enqueueNextExistingWallet(ctx, db, networks, skip)
		if enqueueErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				failures = append(failures, enqueueErr)
				break
			}
			if selected == uuid.Nil {
				// The failure is not attributable to a wallet — the selection
				// itself failed — so there is nothing to record and nothing to
				// skip. Stopping is correct: the next row would fail the same way.
				failures = append(failures, enqueueErr)
				break
			}
			failed++
			skip = append(skip, selected)
			failures = append(failures, enqueueErr)
			if recordErr := recordEnrollmentFailure(
				ctx, db, selected, enqueueErr, DefaultEnrollmentMaxAttempts,
			); recordErr != nil {
				failures = append(failures, recordErr)
				break
			}
			continue
		}
		if !enrolled {
			break
		}
		result.Processed++
	}

	var countErr error
	result.Remaining, countErr = countExistingWalletEnrollment(ctx, db, networks)
	if countErr != nil {
		failures = append(failures, countErr)
	}
	return result, errors.Join(failures...)
}

// recordEnrollmentFailure writes why one wallet could not be enrolled.
//
// It runs in its own transaction because the enrollment transaction has already
// rolled back — that rollback is what removes the half-created jobs, and it is
// also what used to remove every trace that the attempt happened.
//
// A deterministic failure does not spend the budget one attempt at a time.
// "This network has no history plan" and "a requested asset no stream covers"
// answer the same way on every retry, so retrying is a slower way to reach the
// same terminal state with the reason buried in a log line.
func recordEnrollmentFailure(
	ctx context.Context,
	db *gorm.DB,
	walletID uuid.UUID,
	cause error,
	maxAttempts int,
) error {
	code, retryable := enrollmentFailureCode(cause)
	detail := cause.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	result := db.WithContext(ctx).Exec(`
		UPDATE deposit_wallets
		SET history_enrollment_attempts =
			    CASE WHEN ? OR history_enrollment_attempts + 1 >= ? THEN 0
			         ELSE history_enrollment_attempts + 1 END,
		    history_enrollment_error = ?,
		    history_enrollment_error_at = clock_timestamp(),
		    history_sync_status =
			    CASE WHEN ? OR history_enrollment_attempts + 1 >= ? THEN 'failed'
			         ELSE history_sync_status END,
		    history_sync_failure_code =
			    CASE WHEN ? OR history_enrollment_attempts + 1 >= ? THEN ?
			         ELSE history_sync_failure_code END,
		    history_sync_failure_message =
			    CASE WHEN ? OR history_enrollment_attempts + 1 >= ? THEN ?
			         ELSE history_sync_failure_message END,
		    history_sync_failure_retryable =
			    CASE WHEN ? OR history_enrollment_attempts + 1 >= ? THEN ?
			         ELSE history_sync_failure_retryable END,
		    updated_at = clock_timestamp()
		WHERE id = ? AND status = 'active' AND history_sync_status = 'pending'
	`,
		!retryable, maxAttempts,
		detail,
		!retryable, maxAttempts,
		!retryable, maxAttempts, code,
		!retryable, maxAttempts, enrollmentFailureMessage,
		!retryable, maxAttempts, retryable,
		walletID,
	)
	if result.Error != nil {
		return fmt.Errorf("record history enrollment failure for wallet %s: %w", walletID, result.Error)
	}
	if result.RowsAffected == 0 {
		// Another replica moved the row while this attempt was failing. Its
		// state is that replica's to own; nothing here is lost.
		return nil
	}
	return nil
}

const enrollmentFailureMessage = "Wallet history synchronization could not be started for this wallet."

// enrollmentFailureCode maps an enrollment failure to a bounded operator code
// and says whether retrying it can produce a different answer.
func enrollmentFailureCode(cause error) (string, bool) {
	var safe *walletallocation.SafeError
	if errors.As(cause, &safe) && safe != nil {
		code := strings.TrimSpace(safe.Code)
		if code != "" && len(code) <= 100 {
			return code, safe.Retryable
		}
		return "history_enrollment_failed", safe.Retryable
	}
	// An unrecognized failure is treated as retryable: it is far more likely to
	// be a database or transport fault than a permanent property of the wallet,
	// and the attempt bound turns a wrong guess into a bounded delay rather than
	// a permanent one.
	return "history_enrollment_failed", true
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

// enqueueNextExistingWallet enrolls one wallet. It returns which wallet it
// selected so a failure can be recorded against that exact row: without the id,
// a failed attempt is anonymous and the only thing the caller can do with it is
// stop.
func (e *ActivationEnqueuer) enqueueNextExistingWallet(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	skip []uuid.UUID,
) (uuid.UUID, bool, error) {
	if skip == nil {
		skip = []uuid.UUID{}
	}
	var enrolled bool
	var selectedID uuid.UUID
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
			  AND NOT (wallet.id = ANY(?::uuid[]))
			  AND NOT EXISTS (
			      SELECT 1
			      FROM history_backfill_jobs AS history
			      WHERE history.deposit_wallet_id = wallet.id
			        AND history.job_protocol = 1
			        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
			  )
			-- Least-failed first. A wallet that cannot be enrolled sinks below
			-- every wallet that has failed fewer times, so a permanently
			-- poisoned row is retried only after the healthy queue has drained
			-- rather than ahead of it on every pass.
			ORDER BY wallet.history_enrollment_attempts, wallet.created_at, wallet.id
			FOR UPDATE OF wallet SKIP LOCKED
			LIMIT 1
		`, blockchainIDs, uuidArray(skip)).Scan(&wallet)
		if selected.Error != nil {
			return fmt.Errorf("lock existing deposit wallet for history enrollment: %w", selected.Error)
		}
		if selected.RowsAffected == 0 || wallet.ID == uuid.Nil {
			return nil
		}
		selectedID = wallet.ID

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
		// trustedFloor=false: this wallet's address existed before this deployment
		// saw it, so there is no position below which the chain is provably empty.
		// The adapters refuse to certify such a walk rather than believe a
		// newest-first provider's short page.
		if err := e.enqueueHistory(ctx, tx, job, allocation, false); err != nil {
			return fmt.Errorf("enroll existing deposit wallet %s in history: %w", wallet.ID, err)
		}
		// A successful enrollment ends the failure streak this counter measures,
		// in the same transaction that created the jobs.
		//
		// It used to fall only on the failed transition, so the attempts a wallet
		// spent before succeeding stayed on the row forever. They were then
		// charged against the NEXT enrollment cycle — after a job failed and
		// `fiatless history-resume` returned the row to 'pending' — which starts
		// mid-budget and can fail a healthy wallet on its first transient
		// reason. The stale error is cleared with it: a row that is enrolled and
		// running must not still read as one whose enrollment failed.
		if err := tx.Exec(`
			UPDATE deposit_wallets
			SET history_enrollment_attempts = 0,
			    history_enrollment_error = NULL,
			    history_enrollment_error_at = NULL,
			    updated_at = clock_timestamp()
			WHERE id = ?
			  AND (history_enrollment_attempts <> 0 OR history_enrollment_error IS NOT NULL)
		`, wallet.ID).Error; err != nil {
			return fmt.Errorf("reset history enrollment budget for wallet %s: %w", wallet.ID, err)
		}
		enrolled = true
		return nil
	})
	if err != nil {
		return selectedID, false, err
	}
	return selectedID, enrolled, nil
}

// uuidArray renders ids for `= ANY(?)`. GORM expands a Go slice into an IN list,
// which is empty-unsafe; a real array parameter is not.
func uuidArray(ids []uuid.UUID) string {
	rendered := make([]string, 0, len(ids))
	for _, id := range ids {
		rendered = append(rendered, id.String())
	}
	return "{" + strings.Join(rendered, ",") + "}"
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
