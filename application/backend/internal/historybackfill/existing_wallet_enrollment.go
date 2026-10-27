package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const DefaultEnrollmentMaxAttempts = 10

type ExistingWalletEnrollmentResult struct {
	Processed int
	Remaining int64
}

type existingActiveWallet struct {
	ID                   uuid.UUID `gorm:"column:id"`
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
		if e.plans[network].certifiesPreexisting {
			certifiable = append(certifiable, network)
		} else {
			uncertifiable = append(uncertifiable, network)
		}
	}
	if err := refuseUncertifiableMainWallets(ctx, db, uncertifiable); err != nil {
		return ExistingWalletEnrollmentResult{}, err
	}
	if err := reenrollMainWalletsBehindTheManifest(ctx, db, certifiable); err != nil {
		return ExistingWalletEnrollmentResult{}, err
	}

	// The ORDER BY on failed attempts only helps the next pass; within this one, skip what failed.
	skip := make([]uuid.UUID, 0, limit)
	result := ExistingWalletEnrollmentResult{}
	var failures []error
	failed := 0
	open, openCertifiable := networks, certifiable
	for result.Processed+failed < limit && len(open) > 0 {
		selected, enrolled, enqueueErr := e.enqueueNextExistingWallet(ctx, db, open, openCertifiable, skip)
		if enqueueErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				failures = append(failures, enqueueErr)
				break
			}
			if selected.id == uuid.Nil {
				// The selection itself failed; the next row would fail the same way.
				failures = append(failures, enqueueErr)
				break
			}
			failed++
			skip = append(skip, selected.id)
			if _, _, waiting := enrollmentFailureCode(enqueueErr); waiting {
				// The network's scanner is behind: its other wallets would wait alike, so it sits out this pass.
				open, openCertifiable = withoutNetwork(open, selected.network), withoutNetwork(openCertifiable, selected.network)
			} else {
				failures = append(failures, enqueueErr)
			}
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
	result.Remaining, countErr = countExistingWalletEnrollment(ctx, db, networks, certifiable)
	if countErr != nil {
		failures = append(failures, countErr)
	}
	return result, errors.Join(failures...)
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
		         AND revision.activated_at <= clock_timestamp()
		         AND revision.revision > (
		             SELECT COALESCE(MAX(history.allowlist_revision), 0)
		             FROM history_backfill_jobs AS history
		             WHERE history.wallet_id = wallet.id
		               AND history.job_protocol = 1
		               AND history.status = 'completed'
		         )
		   )
	`, blockchainIDs).Error; err != nil {
		return fmt.Errorf("re-enroll main wallets behind the allowlist manifest: %w", err)
	}
	return nil
}

func recordEnrollmentFailure(
	ctx context.Context,
	db *gorm.DB,
	subject enrollmentSubject,
	cause error,
	maxAttempts int,
) error {
	code, retryable, waiting := enrollmentFailureCode(cause)
	detail := cause.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	now, err := dbclock.Wall(db.WithContext(ctx))
	if err != nil {
		return err
	}
	if waiting {
		// Named for the operator, charged nothing: the wallet stays pending until the scanner catches up.
		if _, err := subject.row().update(db.WithContext(ctx), `history_enrollment_error = ?,
			    history_enrollment_error_at = clock_timestamp()`, []any{detail}, now,
			"history_sync_status = 'pending'"); err != nil {
			return fmt.Errorf("record history enrollment wait for %s %s: %w", subject.table, subject.id, err)
		}
		return nil
	}
	if _, err := subject.row().update(db.WithContext(ctx), `history_enrollment_attempts =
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
			!retryable, maxAttempts, enrollmentFailureMessage,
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
	var safe *walletallocation.SafeError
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

func withoutNetwork(networks []uuid.UUID, network uuid.UUID) []uuid.UUID {
	kept := make([]uuid.UUID, 0, len(networks))
	for _, candidate := range networks {
		if candidate != network {
			kept = append(kept, candidate)
		}
	}
	return kept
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
	blockchainIDs, certifiable []uuid.UUID,
	skip []uuid.UUID,
) (enrollmentSubject, bool, error) {
	selected, enrolled, err := e.enqueueNextDepositWallet(ctx, db, blockchainIDs, skip)
	if err != nil || enrolled || len(certifiable) == 0 {
		return selected, enrolled, err
	}
	return e.enqueueNextMainWallet(ctx, db, certifiable, skip)
}

func (e *ActivationEnqueuer) enqueueNextDepositWallet(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	skip []uuid.UUID,
) (enrollmentSubject, bool, error) {
	if skip == nil {
		skip = []uuid.UUID{}
	}
	var enrolled bool
	selected := enrollmentSubject{table: "deposit_wallets"}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var wallet existingActiveWallet
		found := tx.Raw(`
			SELECT wallet.id, wallet.blockchain_id,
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
		if found.Error != nil {
			return fmt.Errorf("lock existing deposit wallet for history enrollment: %w", found.Error)
		}
		if found.RowsAffected == 0 || wallet.ID == uuid.Nil {
			return nil
		}
		selected.id, selected.network = wallet.ID, wallet.BlockchainID

		// Recheck under the lock; terminal jobs don't count, or a resumed wallet would be skipped forever.
		exists, err := liveHistoryJobExists(tx, wallet.WalletID)
		if err != nil || exists {
			return err
		}

		if wallet.BlockchainID == uuid.Nil ||
			wallet.WalletID == uuid.Nil || wallet.WalletID != wallet.ID ||
			strings.TrimSpace(wallet.Address) == "" ||
			strings.TrimSpace(wallet.ActualAddressType) == "" {
			return errors.New("active deposit wallet has invalid immutable allocation identity")
		}

		// No trusted floor: the address predates this deployment.
		if err := e.enqueueHistory(ctx, tx, historyTarget{
			BlockchainID: wallet.BlockchainID, WalletID: wallet.WalletID,
			Address: wallet.Address, DepositWalletID: wallet.ID,
		}, false); err != nil {
			return fmt.Errorf("enroll existing deposit wallet %s in history: %w", wallet.ID, err)
		}
		if err := resetEnrollmentBudget(tx, selected); err != nil {
			return err
		}
		enrolled = true
		return nil
	})
	if err != nil {
		return selected, false, err
	}
	return selected, enrolled, nil
}

func (e *ActivationEnqueuer) enqueueNextMainWallet(
	ctx context.Context,
	db *gorm.DB,
	blockchainIDs []uuid.UUID,
	skip []uuid.UUID,
) (enrollmentSubject, bool, error) {
	if skip == nil {
		skip = []uuid.UUID{}
	}
	var enrolled bool
	selected := enrollmentSubject{table: "wallet_meta"}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var main struct {
			MetaID       uuid.UUID `gorm:"column:id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			WalletID     uuid.UUID `gorm:"column:wallet_id"`
			Address      string    `gorm:"column:address"`
		}
		found := tx.Raw(`
			SELECT meta.id, meta.blockchain_id, wallet.id AS wallet_id, wallet.address
			FROM wallet_meta AS meta
			JOIN wallets AS wallet
			  ON wallet.meta_id = meta.id
			 AND wallet.address = meta.main_wallet
			 AND wallet."index" = 0
			WHERE meta.blockchain_id IN ?
			  AND meta.history_sync_status = 'pending'
			  AND NOT (meta.id = ANY(?::uuid[]))
			  AND NOT EXISTS (
			      SELECT 1
			      FROM history_backfill_jobs AS history
			      WHERE history.wallet_id = wallet.id
			        AND history.job_protocol = 1
			        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
			  )
			ORDER BY meta.history_enrollment_attempts, meta.blockchain_id
			FOR UPDATE OF meta SKIP LOCKED
			LIMIT 1
		`, blockchainIDs, uuidArray(skip)).Scan(&main)
		if found.Error != nil {
			return fmt.Errorf("lock main wallet for history enrollment: %w", found.Error)
		}
		if found.RowsAffected == 0 || main.MetaID == uuid.Nil {
			return nil
		}
		selected.id, selected.network = main.MetaID, main.BlockchainID

		exists, err := liveHistoryJobExists(tx, main.WalletID)
		if err != nil || exists {
			return err
		}
		if err := e.enqueueHistory(ctx, tx, historyTarget{
			BlockchainID: main.BlockchainID, WalletID: main.WalletID, Address: main.Address,
		}, false); err != nil {
			return fmt.Errorf("enroll main wallet %s in history: %w", main.Address, err)
		}
		if err := resetEnrollmentBudget(tx, selected); err != nil {
			return err
		}
		enrolled = true
		return nil
	})
	if err != nil {
		return selected, false, err
	}
	return selected, enrolled, nil
}

func liveHistoryJobExists(tx *gorm.DB, walletID uuid.UUID) (bool, error) {
	var exists bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM history_backfill_jobs
			WHERE wallet_id = ? AND job_protocol = 1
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

// uuidArray feeds = ANY(?): GORM's IN-list expansion of a Go slice is empty-unsafe.
func uuidArray(ids []uuid.UUID) string {
	rendered := make([]string, 0, len(ids))
	for _, id := range ids {
		rendered = append(rendered, id.String())
	}
	return "{" + strings.Join(rendered, ",") + "}"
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
		        AND history.job_protocol = 1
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
		        AND history.job_protocol = 1
		        AND history.status NOT IN ('completed', 'failed', 'dead', 'cancelled')
		  )
	`, certifiable).Scan(&mainWallets)
	if result.Error != nil {
		return 0, fmt.Errorf("count remaining main wallet history enrollment: %w", result.Error)
	}
	return remaining + mainWallets, nil
}
