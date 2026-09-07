package historybackfill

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

// PageWriter validates and persists an adapter-owned payload inside the
// transaction that advances the cursor. Implementations must be idempotent by
// canonical event/effect key.
type PageWriter interface {
	WriteHistoryPage(context.Context, *gorm.DB, Job, Page) error
}

// PageRollbackHandler is an optional post-rollback hook for evidence that must
// outlive a failed page transaction (a canonical content conflict). It must
// ignore unrelated causes.
type PageRollbackHandler interface {
	HandleHistoryPageRollback(context.Context, Job, Page, error) error
}

// pageRollbackHandlerError wraps both the commit cause and the evidence
// failure. The worker treats it as retryable: a deterministic conflict must
// not become terminal until its evidence is durable.
type pageRollbackHandlerError struct {
	commitErr  error
	handlerErr error
}

func (e *pageRollbackHandlerError) Error() string {
	return "history page rollback evidence could not be persisted"
}

func (e *pageRollbackHandlerError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{e.commitErr, e.handlerErr}
}

const pageRollbackHandlerTimeout = 5 * time.Second

type SQLStore struct {
	db     *gorm.DB
	writer PageWriter
}

func NewSQLStore(db *gorm.DB, writer PageWriter) (*SQLStore, error) {
	if db == nil || interfaceIsNil(writer) {
		return nil, errors.New("history backfill SQL store requires a database and page writer")
	}
	return &SQLStore{db: db, writer: writer}, nil
}

type claimedJobRow struct {
	ID                   uuid.UUID       `gorm:"column:id"`
	ProjectID            uuid.UUID       `gorm:"column:project_id"`
	DepositWalletID      uuid.UUID       `gorm:"column:deposit_wallet_id"`
	WalletID             uuid.UUID       `gorm:"column:wallet_id"`
	BlockchainID         uuid.UUID       `gorm:"column:blockchain_id"`
	Address              string          `gorm:"column:address"`
	RoutingTag           *int64          `gorm:"column:routing_tag"`
	HistoryFloorPosition *int64          `gorm:"column:history_floor_position"`
	Provider             string          `gorm:"column:provider"`
	Stream               string          `gorm:"column:stream"`
	Generation           int64           `gorm:"column:generation"`
	FrozenUpperBoundary  json.RawMessage `gorm:"column:frozen_upper_boundary"`
	OpaqueCursor         json.RawMessage `gorm:"column:opaque_cursor"`
	AllowlistRevision    int64           `gorm:"column:allowlist_revision"`
	AttemptCount         int             `gorm:"column:attempt_count"`
	DeliveryCount        int64           `gorm:"column:delivery_count"`
	MaxAttempts          int             `gorm:"column:max_attempts"`
	LeaseOwner           string          `gorm:"column:lease_owner"`
	LeaseAcquiredAt      time.Time       `gorm:"column:lease_acquired_at"`
	LeaseExpiresAt       time.Time       `gorm:"column:lease_expires_at"`
	CreatedAt            time.Time       `gorm:"column:created_at"`
}

func (r claimedJobRow) job() Job {
	return Job{
		ID: r.ID, ProjectID: r.ProjectID, DepositWalletID: r.DepositWalletID, WalletID: r.WalletID,
		BlockchainID: r.BlockchainID, Address: r.Address, RoutingTag: r.RoutingTag,
		HistoryFloorPosition: r.HistoryFloorPosition,
		Provider:             r.Provider, Stream: r.Stream, Generation: r.Generation,
		FrozenUpperBoundary: Boundary(append([]byte(nil), r.FrozenUpperBoundary...)),
		OpaqueCursor:        append(json.RawMessage(nil), r.OpaqueCursor...),
		AllowlistRevision:   r.AllowlistRevision, AttemptCount: r.AttemptCount,
		DeliveryCount: r.DeliveryCount, MaxAttempts: r.MaxAttempts,
		LeaseOwner: r.LeaseOwner, LeaseAcquiredAt: r.LeaseAcquiredAt,
		LeaseExpiresAt: r.LeaseExpiresAt, CreatedAt: r.CreatedAt,
	}
}

// statusRow is the row that carries a job's wallet-level history state:
// deposit_wallets for a deposit wallet, wallet_meta for the network's main
// wallet. Both carry the same history_* columns (migration 17), so one UPDATE
// text serves both; only deposit_wallets has an updated_at to stamp.
type statusRow struct {
	table string
	key   string
	args  []any
}

func subjectOf(job Job) statusRow {
	if !job.IsMainWallet() {
		return statusRow{table: "deposit_wallets", key: "id = ?", args: []any{job.DepositWalletID}}
	}
	return statusRow{
		table: "wallet_meta", key: "id = (SELECT meta_id FROM wallets WHERE id = ?)",
		args: []any{job.WalletID},
	}
}

// update runs one UPDATE against the subject row. set must not name
// updated_at; where is ANDed onto the row key.
func (s statusRow) update(tx *gorm.DB, set string, setArgs []any, now time.Time, where string) (int64, error) {
	query := "UPDATE " + s.table + " SET " + set
	args := append([]any(nil), setArgs...)
	if s.table == "deposit_wallets" {
		query += ", updated_at = ?"
		args = append(args, now)
	}
	query += " WHERE " + s.key
	args = append(args, s.args...)
	if where != "" {
		query += " AND " + where
	}
	result := tx.Exec(query, args...)
	return result.RowsAffected, result.Error
}

func (s statusRow) lock(tx *gorm.DB) error {
	var locked int
	if err := tx.Raw("SELECT 1 FROM "+s.table+" WHERE "+s.key+" FOR UPDATE", s.args...).
		Scan(&locked).Error; err != nil {
		return fmt.Errorf("lock %s for history completion: %w", s.table, err)
	}
	if locked != 1 {
		return fmt.Errorf("%s row disappeared during history completion", s.table)
	}
	return nil
}

func (s statusRow) status(tx *gorm.DB) (string, error) {
	var current string
	if err := tx.Raw("SELECT history_sync_status FROM "+s.table+" WHERE "+s.key, s.args...).
		Scan(&current).Error; err != nil {
		return "", fmt.Errorf("read %s history status: %w", s.table, err)
	}
	return current, nil
}

func (s *SQLStore) Claim(
	ctx context.Context,
	owner string,
	keys []AdapterKey,
	leaseDuration time.Duration,
) (*Job, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" || len(owner) > 255 || leaseDuration <= 0 {
		return nil, errors.New("invalid history backfill lease claim")
	}
	predicate, predicateArgs, err := exactKeyPredicate(keys)
	if err != nil {
		return nil, err
	}
	if predicate == "" {
		return nil, ErrNoJob
	}

	var claimed claimedJobRow
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		expiresAt := historyTime(now.Add(leaseDuration))
		// The main wallet's job has no deposit row; its address and status come
		// from wallets and wallet_meta. A deposit wallet's floor and routing tag
		// are its own; the main wallet has neither.
		query := fmt.Sprintf(`
			WITH candidate AS (
				SELECT job.id, job.wallet_id, job.deposit_wallet_id
				FROM history_backfill_jobs AS job
				JOIN wallets AS wallet ON wallet.id = job.wallet_id
				JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
				LEFT JOIN deposit_wallets AS deposit ON deposit.id = job.deposit_wallet_id
				WHERE job.job_protocol = 1
				  AND COALESCE(deposit.history_sync_status, meta.history_sync_status)
				      IN ('pending', 'running')
				  AND job.attempt_count < job.max_attempts
				  AND (%s)
				  AND (
					(job.status IN ('pending', 'retry') AND job.next_attempt_at <= ?)
					OR (job.status = 'running' AND job.lease_expires_at <= ?)
				  )
				ORDER BY COALESCE(job.next_attempt_at, job.lease_expires_at), job.created_at, job.id
				FOR UPDATE OF job SKIP LOCKED
				LIMIT 1
			)
			UPDATE history_backfill_jobs AS job
			SET status = 'running', delivery_count = job.delivery_count + 1,
				next_attempt_at = NULL, last_attempt_at = ?,
				lease_owner = ?, lease_acquired_at = ?, lease_expires_at = ?,
				updated_at = ?
			FROM candidate
			JOIN wallets AS wallet ON wallet.id = candidate.wallet_id
			LEFT JOIN deposit_wallets AS deposit ON deposit.id = candidate.deposit_wallet_id
			WHERE job.id = candidate.id
			RETURNING job.id, job.project_id, job.deposit_wallet_id, job.wallet_id, job.blockchain_id,
				COALESCE(deposit.address, wallet.address) AS address,
				deposit.routing_tag, deposit.history_floor_position,
				job.provider, job.stream,
				job.generation, job.frozen_upper_boundary, job.opaque_cursor,
				job.allowlist_revision, job.attempt_count, job.delivery_count,
				job.max_attempts, job.lease_owner, job.lease_acquired_at,
				job.lease_expires_at, job.created_at
		`, predicate)
		args := append(predicateArgs, now, now, now, owner, now, expiresAt, now)
		result := tx.Raw(query, args...).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim history backfill job: %w", result.Error)
		}
		if result.RowsAffected == 0 || claimed.ID == uuid.Nil {
			return ErrNoJob
		}
		if _, err := subjectOf(claimed.job()).update(tx,
			"history_sync_status = 'running'", nil, now,
			"history_sync_status = 'pending'"); err != nil {
			return fmt.Errorf("mark wallet history running: %w", err)
		}
		return appendHistoryEvent(tx, claimed.job(), "wallet.history_sync.started",
			fmt.Sprintf("delivery:%d", claimed.DeliveryCount), "running", now, nil)
	})
	if err != nil {
		return nil, err
	}
	job := claimed.job()
	return &job, nil
}

func (s *SQLStore) Heartbeat(ctx context.Context, job Job, leaseDuration time.Duration) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	if leaseDuration <= 0 {
		return errors.New("history backfill heartbeat lease must be positive")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET lease_expires_at = ?, updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, historyTime(now.Add(leaseDuration)), now,
			job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("heartbeat history backfill job: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *SQLStore) CommitPage(ctx context.Context, job Job, page Page) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	if err := page.validate(job.OpaqueCursor); err != nil {
		return err
	}
	commitErr := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked int
		if err := tx.Raw(`
			SELECT 1
			FROM history_backfill_jobs
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
			FOR UPDATE
		`, job.ID, job.LeaseOwner, job.LeaseAcquiredAt).Scan(&locked).Error; err != nil {
			return fmt.Errorf("lock history page lease: %w", err)
		}
		if locked != 1 {
			return ErrLeaseLost
		}
		if err := s.writer.WriteHistoryPage(ctx, tx, job, page); err != nil {
			return err
		}
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET opaque_cursor = ?::jsonb, attempt_count = 0,
				last_error = NULL, last_error_at = NULL, updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, string(page.OpaqueCursor), now, job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("commit history page cursor: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return appendHistoryEvent(tx, job, "wallet.history_sync.page_committed",
			fmt.Sprintf("delivery:%d", job.DeliveryCount), "running", now,
			map[string]any{"done": page.Done})
	})
	if commitErr == nil {
		return nil
	}
	handler, ok := s.writer.(PageRollbackHandler)
	if !ok {
		return commitErr
	}
	hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageRollbackHandlerTimeout)
	defer cancel()
	if hookErr := handler.HandleHistoryPageRollback(hookCtx, job, page, commitErr); hookErr != nil {
		return &pageRollbackHandlerError{commitErr: commitErr, handlerErr: hookErr}
	}
	return commitErr
}

func (s *SQLStore) Yield(ctx context.Context, job Job) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = 'pending', next_attempt_at = ?, attempt_count = 0,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, now, now, job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("yield history backfill job: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *SQLStore) Complete(ctx context.Context, job Job) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = 'completed', next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				completed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, now, now, job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("complete history backfill job: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		if err := appendHistoryEvent(tx, job, "wallet.history_sync.stream_completed",
			"terminal", "completed", now, nil); err != nil {
			return err
		}

		// Serialize the wallet's streams before asking whether all are finished:
		// two completing at once would each see the other still running and
		// leave the wallet at 'running' forever. Locked AFTER the job row, the
		// order every other writer here uses.
		subject := subjectOf(job)
		if err := subject.lock(tx); err != nil {
			return err
		}

		remaining, live, err := unsynchronizedStreams(tx, job.WalletID)
		if err != nil {
			return err
		}
		if remaining != 0 {
			if live != 0 {
				// A sibling stream is still working and will ask again when done.
				return nil
			}
			// Every unfinished stream is terminal, so nothing will ever move this
			// wallet again: left at 'running' it is unreachable by enrollment
			// (which selects 'pending') and by ResumeWalletHistory (which accepts
			// only 'failed'). 'failed' is both truthful and operable.
			return failWalletForUnrepairedStream(tx, job, now)
		}
		rows, err := subject.update(tx, `history_sync_status = 'completed',
				history_sync_completed_at = ?,
				history_sync_failure_code = NULL,
				history_sync_failure_message = NULL,
				history_sync_failure_retryable = NULL`,
			[]any{now}, now, "history_sync_status IN ('pending', 'running')")
		if err != nil {
			return fmt.Errorf("complete wallet history: %w", err)
		}
		if rows != 1 {
			return errors.New("wallet history completion state changed concurrently")
		}
		return appendHistoryEvent(tx, job, "wallet.history_sync.completed",
			"terminal", "completed", now, nil)
	})
}

// unsynchronizedStreams counts the wallet's streams whose NEWEST generation is
// not 'completed', and how many of those can still make progress. The newest
// generation per (provider, stream) is the only question that works: counting
// every row never completes a wallet a resume repaired (the failed generation
// stays failed, terminal jobs being immutable), and excluding terminal rows
// completes a wallet whose token stream failed unrepaired. The terminal set
// matches ck_history_backfill_jobs_terminal. Keyed on the wallets row, which
// a deposit wallet and the main wallet both have.
func unsynchronizedStreams(
	tx *gorm.DB, walletID uuid.UUID,
) (remaining, live int64, err error) {
	var counts struct {
		Remaining int64 `gorm:"column:remaining"`
		Live      int64 `gorm:"column:live"`
	}
	if err := tx.Raw(`
		SELECT COUNT(*) FILTER (WHERE newest.status <> 'completed') AS remaining,
		       COUNT(*) FILTER (
		           WHERE newest.status NOT IN
		                 ('completed', 'failed', 'dead', 'cancelled')
		       ) AS live
		FROM (
			SELECT DISTINCT ON (job.provider, job.stream) job.status
			FROM history_backfill_jobs AS job
			WHERE job.wallet_id = ? AND job.job_protocol = 1
			ORDER BY job.provider, job.stream, job.generation DESC
		) AS newest
	`, walletID).Scan(&counts).Error; err != nil {
		return 0, 0, fmt.Errorf("count unsynchronized history streams: %w", err)
	}
	return counts.Remaining, counts.Live, nil
}

func (s *SQLStore) Retry(ctx context.Context, job Job, failure SafeError, delay time.Duration) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	failure = normalizeFailure(&failure)
	if !failure.Retryable || delay <= 0 || job.AttemptCount+1 >= job.MaxAttempts {
		return errors.New("history retry requires a retryable failure with budget remaining")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		nextAttempt := historyTime(now.Add(delay))
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = 'retry', attempt_count = attempt_count + 1,
				next_attempt_at = ?, lease_owner = NULL,
				lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = ?, last_error_at = ?, updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, nextAttempt, internalFailureText(failure), now, now,
			job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("retry history backfill job: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return appendHistoryEvent(tx, job, "wallet.history_sync.retry_scheduled",
			fmt.Sprintf("failure:%d", job.AttemptCount+1), "running", now,
			map[string]any{"code": failure.Code})
	})
}

func (s *SQLStore) Fail(ctx context.Context, job Job, failure SafeError) error {
	failure = normalizeFailure(&failure)
	return s.terminalFailure(ctx, job, failure, "failed")
}

func (s *SQLStore) Exhaust(ctx context.Context, job Job, failure SafeError) error {
	failure = normalizeFailure(&failure)
	failure.Code = "history_backfill_attempts_exhausted"
	failure.PublicMessage = "Wallet history synchronization could not be completed."
	failure.Retryable = false
	return s.terminalFailure(ctx, job, failure, "dead")
}

func (s *SQLStore) terminalFailure(
	ctx context.Context,
	job Job,
	failure SafeError,
	status string,
) error {
	if err := validateHistoryLease(job); err != nil {
		return err
	}
	increment := 1
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = ?, attempt_count = attempt_count + ?, next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = ?, last_error_at = ?, completed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'running' AND lease_owner = ?
			  AND lease_acquired_at = ? AND lease_expires_at > clock_timestamp()
		`, status, increment, internalFailureText(failure), now, now, now,
			job.ID, job.LeaseOwner, job.LeaseAcquiredAt)
		if result.Error != nil {
			return fmt.Errorf("terminally fail history backfill job: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		if err := markHistoryFailed(tx, job, failure, now); err != nil {
			return err
		}
		return appendHistoryEvent(tx, job, "wallet.history_sync.failed", "terminal",
			"failed", now, map[string]any{"code": failure.Code})
	})
}

func (s *SQLStore) FinalizeExhausted(ctx context.Context, keys []AdapterKey) (bool, error) {
	predicate, predicateArgs, err := exactKeyPredicate(keys)
	if err != nil {
		return false, err
	}
	if predicate == "" {
		return false, nil
	}
	var exhausted claimedJobRow
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := historyDatabaseTime(tx)
		if err != nil {
			return err
		}
		query := fmt.Sprintf(`
			WITH candidate AS (
				SELECT job.id, job.wallet_id, job.deposit_wallet_id
				FROM history_backfill_jobs AS job
				JOIN wallets AS wallet ON wallet.id = job.wallet_id
				JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
				LEFT JOIN deposit_wallets AS deposit ON deposit.id = job.deposit_wallet_id
				WHERE job.job_protocol = 1
				  AND COALESCE(deposit.history_sync_status, meta.history_sync_status)
				      IN ('pending', 'running')
				  AND job.attempt_count >= job.max_attempts
				  AND (%s)
				  AND (
					(job.status IN ('pending', 'retry') AND job.next_attempt_at <= ?)
					OR (job.status = 'running' AND job.lease_expires_at <= ?)
				  )
				ORDER BY COALESCE(job.next_attempt_at, job.lease_expires_at), job.created_at, job.id
				FOR UPDATE OF job SKIP LOCKED
				LIMIT 1
			)
			UPDATE history_backfill_jobs AS job
			SET status = 'dead', next_attempt_at = NULL,
				lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				last_error = 'history backfill failed with code history_backfill_attempts_exhausted',
				last_error_at = ?, completed_at = ?, updated_at = ?
			FROM candidate
			JOIN wallets AS wallet ON wallet.id = candidate.wallet_id
			LEFT JOIN deposit_wallets AS deposit ON deposit.id = candidate.deposit_wallet_id
			WHERE job.id = candidate.id
			RETURNING job.id, job.project_id, job.deposit_wallet_id, job.wallet_id, job.blockchain_id,
				COALESCE(deposit.address, wallet.address) AS address,
				deposit.routing_tag, deposit.history_floor_position,
				job.provider, job.stream,
				job.generation, job.frozen_upper_boundary, job.opaque_cursor,
				job.allowlist_revision, job.attempt_count, job.delivery_count,
				job.max_attempts, ''::text AS lease_owner,
				?::timestamptz AS lease_acquired_at, ?::timestamptz AS lease_expires_at,
				job.created_at
		`, predicate)
		args := append(predicateArgs, now, now, now, now, now, now, now)
		result := tx.Raw(query, args...).Scan(&exhausted)
		if result.Error != nil {
			return fmt.Errorf("finalize exhausted history backfill job: %w", result.Error)
		}
		if result.RowsAffected == 0 || exhausted.ID == uuid.Nil {
			return ErrNoJob
		}
		failure := SafeError{
			Code:          "history_backfill_attempts_exhausted",
			PublicMessage: "Wallet history synchronization could not be completed.",
		}
		job := exhausted.job()
		if err := markHistoryFailed(tx, job, failure, now); err != nil {
			return err
		}
		return appendHistoryEvent(tx, job, "wallet.history_sync.failed", "terminal",
			"failed", now, map[string]any{"code": failure.Code})
	})
	if errors.Is(err, ErrNoJob) {
		return false, nil
	}
	return exhausted.ID != uuid.Nil, err
}

func exactKeyPredicate(keys []AdapterKey) (string, []any, error) {
	if len(keys) == 0 {
		return "", nil, nil
	}
	parts := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys)*3)
	seen := make(map[AdapterKey]struct{}, len(keys))
	for _, key := range keys {
		if err := key.validate(); err != nil {
			return "", nil, err
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		parts = append(parts, "(job.blockchain_id = ? AND job.provider = ? AND job.stream = ?)")
		args = append(args, key.BlockchainID, key.Provider, key.Stream)
	}
	return strings.Join(parts, " OR "), args, nil
}

func validateHistoryLease(job Job) error {
	if job.ID == uuid.Nil || job.WalletID == uuid.Nil ||
		(job.DepositWalletID == uuid.Nil) != (job.ProjectID == uuid.Nil) ||
		job.BlockchainID == uuid.Nil || strings.TrimSpace(job.LeaseOwner) == "" ||
		job.LeaseAcquiredAt.IsZero() || job.LeaseExpiresAt.IsZero() ||
		!job.LeaseExpiresAt.After(job.LeaseAcquiredAt) || job.MaxAttempts <= 0 {
		return errors.New("invalid history backfill lease")
	}
	return nil
}

// failWalletForUnrepairedStream records the wallet's terminal state when a
// completing stream finds every sibling already terminal. Unlike
// markHistoryFailed it appends the outbox evidence, and it accepts a wallet
// another replica already moved to 'failed': two replicas may hold one
// wallet's two streams, and rolling back here would discard this job's page
// work.
func failWalletForUnrepairedStream(tx *gorm.DB, job Job, now time.Time) error {
	failure := normalizeFailure(&SafeError{
		Code: "history_backfill_stream_unrepaired",
		PublicMessage: "Wallet history synchronization is incomplete and " +
			"needs to be retried.",
	})
	subject := subjectOf(job)
	rows, err := failHistoryStatus(tx, subject, failure, now)
	if err != nil {
		return fmt.Errorf("fail wallet history for an unrepaired stream: %w", err)
	}
	if rows == 0 {
		// Only 'failed' is benign: another replica recorded the same truth first.
		current, err := subject.status(tx)
		if err != nil {
			return err
		}
		if current != "failed" {
			return fmt.Errorf("wallet history is %q while a stream is unrepaired", current)
		}
		return nil
	}
	return appendHistoryEvent(tx, job, "wallet.history_sync.failed", "terminal",
		"failed", now, map[string]any{"code": failure.Code})
}

func markHistoryFailed(tx *gorm.DB, job Job, failure SafeError, now time.Time) error {
	rows, err := failHistoryStatus(tx, subjectOf(job), failure, now)
	if err != nil {
		return fmt.Errorf("fail wallet history: %w", err)
	}
	if rows != 1 {
		return errors.New("wallet history failure state changed concurrently")
	}
	return nil
}

func failHistoryStatus(tx *gorm.DB, subject statusRow, failure SafeError, now time.Time) (int64, error) {
	return subject.update(tx, `history_sync_status = 'failed',
			history_sync_failure_code = ?, history_sync_failure_message = ?,
			history_sync_failure_retryable = ?, history_sync_completed_at = NULL`,
		[]any{failure.Code, failure.PublicMessage, false}, now,
		"history_sync_status IN ('pending', 'running')")
}

func appendHistoryEvent(
	tx *gorm.DB,
	job Job,
	eventType, suffix, status string,
	occurredAt time.Time,
	extra map[string]any,
) error {
	// The main wallet's events name its wallets row and carry no project, so
	// the webhook fan-out (which is per project) delivers them nowhere: the
	// treasury is not a merchant's aggregate.
	aggregateType, aggregateID := "deposit_wallet", job.DepositWalletID
	var projectID *uuid.UUID
	if job.IsMainWallet() {
		aggregateType, aggregateID = "main_wallet", job.WalletID
	} else {
		owner := job.ProjectID
		projectID = &owner
	}
	payload := map[string]any{
		"wallet_id": aggregateID, "network_id": job.BlockchainID,
		"history_job_id": job.ID, "provider": job.Provider,
		"stream": job.Stream, "generation": job.Generation, "status": status,
	}
	for key, value := range extra {
		payload[key] = value
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal history outbox event: %w", err)
	}
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: projectID,
		DeduplicationKey: "history_job:" + job.ID.String() + ":" + eventType + ":" + suffix,
		EventType:        eventType, AggregateType: aggregateType, AggregateID: aggregateID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(encoded), OccurredAt: occurredAt,
		AvailableAt: occurredAt, CreatedAt: occurredAt,
	}
	if err := tx.Omit(clause.Associations).Create(&event).Error; err != nil {
		return fmt.Errorf("append history outbox event: %w", err)
	}
	return nil
}

func historyTime(value time.Time) time.Time { return value.UTC().Truncate(time.Microsecond) }

func historyDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read PostgreSQL clock: %w", err)
	}
	return historyTime(now), nil
}
