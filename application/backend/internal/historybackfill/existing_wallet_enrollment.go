package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fiatless/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const DefaultEnrollmentMaxAttempts = 10

type ExistingWalletEnrollmentResult struct {
	Processed int
	Remaining int64
}

type enrollmentSubject struct {
	table   string
	id      uuid.UUID
	network uuid.UUID
}

func (s enrollmentSubject) row() statusRow {
	key := "id = ?"
	if s.table == "deposit_wallets" {
		key = "id = ? AND status = 'active'"
	}
	return statusRow{table: s.table, key: key, args: []any{s.id}}
}

type enrollmentCandidate struct {
	subject enrollmentSubject
	target  historyTarget
}

// Deposit wallets are enrolled before main wallets: their history gates sweeping.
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
	var certifiable, uncertifiable []uuid.UUID
	for _, network := range networks {
		// A probe-only plan walks no main wallet: it stays as it is.
		switch plan := e.plans[network]; {
		case len(plan.streams) == 0:
		case plan.certifiesPreexisting:
			certifiable = append(certifiable, network)
		default:
			uncertifiable = append(uncertifiable, network)
		}
	}
	if err := refuseUncertifiableMainWallets(ctx, db, uncertifiable); err != nil {
		return ExistingWalletEnrollmentResult{}, err
	}
	if err := reenrollMainWalletsBehindTheManifest(ctx, db, certifiable); err != nil {
		return ExistingWalletEnrollmentResult{}, err
	}

	result := ExistingWalletEnrollmentResult{}
	var failures []error
	spent := 0
	for _, network := range networks {
		if spent >= limit {
			break
		}
		plan := e.plans[network]
		if plan.freshness != nil {
			certified, failed, err := certifyDepositWallets(ctx, db, network, plan.freshness, limit-spent)
			result.Processed += certified
			spent += certified + failed
			if err != nil {
				failures = append(failures, err)
				if ctx.Err() != nil {
					break
				}
			}
			if len(plan.streams) == 0 || spent >= limit {
				continue
			}
		}
		enrolled, failed, err := e.enrollNetwork(
			ctx, db, network, slices.Contains(certifiable, network), plan.freshness == nil, limit-spent)
		result.Processed += enrolled
		spent += enrolled + failed
		if err != nil {
			failures = append(failures, err)
			if ctx.Err() != nil {
				break
			}
		}
	}

	var countErr error
	result.Remaining, countErr = countExistingWalletEnrollment(ctx, db, networks, certifiable)
	if countErr != nil {
		failures = append(failures, countErr)
	}
	return result, errors.Join(failures...)
}

// One transaction a network: its boundary is frozen once, under one checkpoint lock, for every wallet it enrolls,
// so a burst of new wallets takes the lock once, not once a wallet.
func (e *ActivationEnqueuer) enrollNetwork(
	ctx context.Context, db *gorm.DB, network uuid.UUID, certifiable, deposits bool, budget int,
) (int, int, error) {
	enrolled, failed := 0, 0
	var failures []error
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidates, err := lockEnrollmentCandidates(tx, network, certifiable, deposits, budget)
		if err != nil || len(candidates) == 0 {
			return err
		}
		boundary, err := e.freezeBoundary(tx, network)
		if err != nil {
			if _, _, waiting := enrollmentFailureCode(err); waiting {
				// The network sits out this pass: named on its first wallet for the operator, charged nothing.
				return recordEnrollmentFailure(tx, candidates[0].subject, err, DefaultEnrollmentMaxAttempts)
			}
			return err
		}
		for _, candidate := range candidates {
			// A savepoint each: one wallet that cannot be enrolled must not undo the others.
			enqueueErr := tx.Transaction(func(attempt *gorm.DB) error {
				// Recheck under the lock; terminal jobs don't count, or a resumed wallet would be skipped forever.
				if exists, err := liveHistoryJobExists(attempt, candidate.target.WalletID); err != nil || exists {
					return err
				}
				if err := boundary.enqueue(attempt, candidate.target); err != nil {
					return err
				}
				return resetEnrollmentBudget(attempt, candidate.subject)
			})
			if enqueueErr == nil {
				enrolled++
				continue
			}
			failed++
			failures = append(failures, fmt.Errorf("enroll %s %s in history: %w",
				candidate.subject.table, candidate.subject.id, enqueueErr))
			if err := recordEnrollmentFailure(tx, candidate.subject, enqueueErr, DefaultEnrollmentMaxAttempts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// Rolled back: nothing this transaction enrolled or recorded stands.
		return 0, 0, errors.Join(append(failures, err)...)
	}
	return enrolled, failed, errors.Join(failures...)
}

// Skip-locked, so another replica's pass and this one never enroll one wallet twice nor wait on each other.
func lockEnrollmentCandidates(
	tx *gorm.DB, network uuid.UUID, certifiable, withDeposits bool, budget int,
) ([]enrollmentCandidate, error) {
	var deposits []struct {
		ID       uuid.UUID `gorm:"column:id"`
		WalletID uuid.UUID `gorm:"column:wallet_id"`
		Address  string    `gorm:"column:address"`
	}
	if withDeposits {
		if err := tx.Raw(`
		SELECT wallet.id, wallet.wallet_id, wallet.address
		FROM deposit_wallets AS wallet
		WHERE wallet.blockchain_id = ?
		  AND wallet.status = 'active'
		  AND wallet.history_sync_status = 'pending'
		  AND NOT EXISTS (
		      SELECT 1
		      FROM history_backfill_jobs AS history
		      WHERE history.deposit_wallet_id = wallet.id
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
		-- Least-failed first: a poisoned row is retried only after the healthy queue has drained.
		ORDER BY wallet.history_enrollment_attempts, wallet.created_at, wallet.id
		FOR UPDATE OF wallet SKIP LOCKED
		LIMIT ?
	`, network, budget).Scan(&deposits).Error; err != nil {
			return nil, fmt.Errorf("lock deposit wallets for history enrollment: %w", err)
		}
	}
	candidates := make([]enrollmentCandidate, 0, len(deposits)+1)
	for _, deposit := range deposits {
		candidates = append(candidates, enrollmentCandidate{
			subject: enrollmentSubject{table: "deposit_wallets", id: deposit.ID, network: network},
			target: historyTarget{
				BlockchainID: network, WalletID: deposit.WalletID, Address: deposit.Address, DepositWalletID: deposit.ID,
			},
		})
	}
	if !certifiable || len(candidates) >= budget {
		return candidates, nil
	}
	var main struct {
		MetaID   uuid.UUID `gorm:"column:id"`
		WalletID uuid.UUID `gorm:"column:wallet_id"`
		Address  string    `gorm:"column:address"`
	}
	found := tx.Raw(`
		SELECT meta.id, wallet.id AS wallet_id, wallet.address
		FROM wallet_meta AS meta
		JOIN wallets AS wallet
		  ON wallet.meta_id = meta.id
		 AND wallet.address = meta.main_wallet
		 AND wallet."index" = 0
		WHERE meta.blockchain_id = ?
		  AND meta.history_sync_status = 'pending'
		  AND NOT EXISTS (
		      SELECT 1
		      FROM history_backfill_jobs AS history
		      WHERE history.wallet_id = wallet.id
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
		FOR UPDATE OF meta SKIP LOCKED
		LIMIT 1
	`, network).Scan(&main)
	if found.Error != nil {
		return nil, fmt.Errorf("lock main wallet for history enrollment: %w", found.Error)
	}
	if found.RowsAffected == 1 && main.MetaID != uuid.Nil {
		candidates = append(candidates, enrollmentCandidate{
			subject: enrollmentSubject{table: "wallet_meta", id: main.MetaID, network: network},
			target:  historyTarget{BlockchainID: network, WalletID: main.WalletID, Address: main.Address},
		})
	}
	return candidates, nil
}

const MainWalletUncertifiableCode = "history_main_wallet_uncertifiable"

const mainWalletUncertifiableMessage = "This network's history provider cannot certify " +
	"coverage for an address this deployment did not allocate, so the main wallet's " +
	"history cannot be walked and its balance stays partial."

func refuseUncertifiableMainWallets(ctx context.Context, db *gorm.DB, blockchainIDs []uuid.UUID) error {
	if len(blockchainIDs) == 0 {
		return nil
	}
	if err := db.WithContext(ctx).Exec(`
		UPDATE wallet_meta
		SET history_sync_status = 'failed',
		    history_sync_failure_code = ?,
		    history_sync_failure_message = ?,
		    history_sync_failure_retryable = false,
		    history_sync_completed_at = NULL
		WHERE blockchain_id IN ? AND history_sync_status = 'pending'
	`, MainWalletUncertifiableCode, mainWalletUncertifiableMessage, blockchainIDs).Error; err != nil {
		return fmt.Errorf("record uncertifiable main wallets: %w", err)
	}
	return nil
}

// A token admitted after a main wallet's walk has no history, overstating the mostly outbound
// treasury, so the wallet returns to 'pending' and re-walks the whole manifest.
func reenrollMainWalletsBehindTheManifest(
	ctx context.Context, db *gorm.DB, blockchainIDs []uuid.UUID,
) error {
	if len(blockchainIDs) == 0 {
		return nil
	}
	if err := db.WithContext(ctx).Exec(`
		UPDATE wallet_meta AS meta
		   SET history_sync_status = 'pending',
		       history_sync_completed_at = NULL
		  FROM wallets AS wallet
		 WHERE wallet.meta_id = meta.id
		   AND wallet.address = meta.main_wallet
		   AND wallet."index" = 0
		   AND meta.blockchain_id IN ?
		   AND meta.history_sync_status = 'completed'
		   AND EXISTS (
		       SELECT 1
		       FROM asset_allowlist_revisions AS revision
		       WHERE revision.blockchain_id = meta.blockchain_id
		         AND revision.revision > (
		             SELECT COALESCE(MAX(history.allowlist_revision), 0)
		             FROM history_backfill_jobs AS history
		             WHERE history.wallet_id = wallet.id
		               AND history.status = 'completed'
		         )
		   )
	`, blockchainIDs).Error; err != nil {
		return fmt.Errorf("re-enroll main wallets behind the allowlist manifest: %w", err)
	}
	return nil
}

func recordEnrollmentFailure(tx *gorm.DB, subject enrollmentSubject, cause error, maxAttempts int) error {
	code, retryable, waiting := enrollmentFailureCode(cause)
	message := enrollmentFailureMessage
	var safe *SafeError
	if errors.As(cause, &safe) && safe != nil && strings.TrimSpace(safe.PublicMessage) != "" {
		message = strings.TrimSpace(safe.PublicMessage)
	}
	detail := cause.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	now, err := dbclock.Wall(tx)
	if err != nil {
		return err
	}
	if waiting {
		// Named for the operator, charged nothing: the wallet stays pending until the scanner catches up.
		if _, err := subject.row().update(tx, `history_enrollment_error = ?,
			    history_enrollment_error_at = clock_timestamp()`, []any{detail}, now,
			"history_sync_status = 'pending'"); err != nil {
			return fmt.Errorf("record history enrollment wait for %s %s: %w", subject.table, subject.id, err)
		}
		return nil
	}
	if _, err := subject.row().update(tx, `history_enrollment_attempts =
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
			         ELSE history_sync_failure_retryable END`,
		[]any{
			!retryable, maxAttempts,
			detail,
			!retryable, maxAttempts,
			!retryable, maxAttempts, code,
			!retryable, maxAttempts, message,
			!retryable, maxAttempts, retryable,
		}, now, "history_sync_status = 'pending'"); err != nil {
		// Zero rows is benign: another replica moved the row meanwhile.
		return fmt.Errorf("record history enrollment failure for %s %s: %w", subject.table, subject.id, err)
	}
	return nil
}

const enrollmentFailureMessage = "Wallet history synchronization could not be started for this wallet."

// Returns the code, whether it is retryable, and whether it is back-pressure, which spends nothing.
func enrollmentFailureCode(cause error) (string, bool, bool) {
	var safe *SafeError
	if errors.As(cause, &safe) && safe != nil {
		code := strings.TrimSpace(safe.Code)
		waiting := safe.Retryable && safe.BackPressure
		if code != "" && len(code) <= 100 {
			return code, safe.Retryable, waiting
		}
		return "history_enrollment_failed", safe.Retryable, waiting
	}
	// An unrecognized failure is more likely transport than the wallet; the attempt bound caps a wrong guess.
	return "history_enrollment_failed", true, false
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

func liveHistoryJobExists(tx *gorm.DB, walletID uuid.UUID) (bool, error) {
	var exists bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM history_backfill_jobs
			WHERE wallet_id = ?
			  AND status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		)
	`, walletID).Scan(&exists).Error; err != nil {
		return false, fmt.Errorf("recheck existing wallet history enrollment: %w", err)
	}
	return exists, nil
}

// Without this, attempts spent before a success would be charged to the next cycle after a resume.
func resetEnrollmentBudget(tx *gorm.DB, subject enrollmentSubject) error {
	now, err := dbclock.Wall(tx)
	if err != nil {
		return err
	}
	if _, err := subject.row().update(tx, `history_enrollment_attempts = 0,
		    history_enrollment_error = NULL,
		    history_enrollment_error_at = NULL`, nil, now,
		"(history_enrollment_attempts <> 0 OR history_enrollment_error IS NOT NULL)"); err != nil {
		return fmt.Errorf("reset history enrollment budget for %s %s: %w", subject.table, subject.id, err)
	}
	return nil
}

func countExistingWalletEnrollment(
	ctx context.Context, db *gorm.DB, blockchainIDs, certifiable []uuid.UUID,
) (int64, error) {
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
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
	`, blockchainIDs).Scan(&remaining)
	if result.Error != nil {
		return 0, fmt.Errorf("count remaining existing wallet history enrollment: %w", result.Error)
	}
	if len(certifiable) == 0 {
		return remaining, nil
	}
	var mainWallets int64
	result = db.WithContext(ctx).Raw(`
		SELECT COUNT(*)
		FROM wallet_meta AS meta
		JOIN wallets AS wallet
		  ON wallet.meta_id = meta.id
		 AND wallet.address = meta.main_wallet
		 AND wallet."index" = 0
		WHERE meta.blockchain_id IN ?
		  AND meta.history_sync_status = 'pending'
		  AND NOT EXISTS (
		      SELECT 1
		      FROM history_backfill_jobs AS history
		      WHERE history.wallet_id = wallet.id
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
	`, certifiable).Scan(&mainWallets)
	if result.Error != nil {
		return 0, fmt.Errorf("count remaining main wallet history enrollment: %w", result.Error)
	}
	return remaining + mainWallets, nil
}
