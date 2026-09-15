package outbound

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// AttemptsExhaustedCode is the failure code the lifecycle trigger announces as
// withdrawal.attempts_exhausted rather than withdrawal.failed.
const AttemptsExhaustedCode = "attempts_exhausted"

// ReleaseHolds releases every active hold of one withdrawal under one reason.
// Safe only on the caller's proof that nothing the withdrawal signed can pay anyone.
func ReleaseHolds(tx *gorm.DB, withdrawalID uuid.UUID, owner, reason string) error {
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?,
		       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, reason, owner, withdrawalID)
	if released.Error != nil {
		return fmt.Errorf("release the stranded holds: %w", released.Error)
	}
	return nil
}

// FailExhausted closes a withdrawal with no attempts left and provably nothing
// on chain. The generic reaper refuses every withdrawal with a signed intent,
// so the lane with the proof must close it or its holds stay active forever.
// tx_hash and broadcast_at are cleared: the proof says that transaction never
// landed.
func FailExhausted(tx *gorm.DB, withdrawalID uuid.UUID, fence int64, owner string) error {
	if err := ReleaseHolds(tx, withdrawalID, owner, AttemptsExhaustedCode); err != nil {
		return err
	}
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?,
		       failure_message = 'every delivery attempt was spent and no signed transaction reached the chain',
		       failure_retryable = FALSE,
		       next_attempt_at = NULL, tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('queued', 'signing', 'broadcast')
		   AND lease_fencing_token = ?
	`, AttemptsExhaustedCode, AttemptsExhaustedCode, withdrawalID, fence)
	if failed.Error != nil {
		return fmt.Errorf("close the exhausted withdrawal: %w", failed.Error)
	}
	if failed.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// RequeueSigning returns a `signing` or `broadcast` withdrawal to the queue on
// the chain's proof that nothing it signed can pay anyone, recording the
// reason. The holds are the caller's: which of them the proof covers is
// chain-specific. For a `broadcast` row the lifecycle trigger demands the
// family's own absence proof, so a wrong caller is refused at the schema.
// ck_withdrawals_prebroadcast refuses a queued row that still carries a hash.
func RequeueSigning(
	tx *gorm.DB, withdrawalID uuid.UUID, fence int64, retryDelay time.Duration, reason string,
) error {
	requeued := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       tx_hash = NULL, broadcast_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('signing', 'broadcast') AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), reason, withdrawalID, fence)
	if requeued.Error != nil {
		return fmt.Errorf("requeue the unsent withdrawal: %w", requeued.Error)
	}
	if requeued.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// Loops is what one lane schedules. Recover may be nil: Bitcoin requeues
// inside its broadcast and checks crash-after-send at the top of sign-and-send.
type Loops struct {
	// Chain is the name in the task names: "canonical-<chain>-withdrawal-…".
	Chain string
	// BroadcastTimeout must outlive the lease acquisition plus the send, or a
	// slow node looks like a hung task.
	BroadcastTimeout time.Duration
	// PollInterval paces recovery and settlement; sign-and-send runs at a
	// third of it (tasks.Pace) because a claimed withdrawal holds a signed
	// transaction against a window.
	PollInterval time.Duration
	ProcessNext  func(context.Context) error
	Recover      func(context.Context) error
	Settle       func(context.Context) error
}

// Tasks builds the durable loops: sign-and-send, recovery of a send whose
// outcome was never learned, and settlement.
func Tasks(loops Loops) []tasks.Task {
	slow, broadcast := tasks.Pace(loops.PollInterval)
	recovery, settlement := slow, slow
	scheduled := []tasks.Task{{
		Name:    "canonical-" + loops.Chain + "-withdrawal-broadcast",
		Timeout: loops.BroadcastTimeout, CycleDelay: &broadcast, Do: loops.ProcessNext,
	}}
	if loops.Recover != nil {
		scheduled = append(scheduled, tasks.Task{
			Name:    "canonical-" + loops.Chain + "-withdrawal-recovery",
			Timeout: time.Minute, CycleDelay: &recovery, Do: loops.Recover,
		})
	}
	return append(scheduled, tasks.Task{
		Name:    "canonical-" + loops.Chain + "-withdrawal-settlement",
		Timeout: time.Minute, CycleDelay: &settlement, Do: loops.Settle,
	})
}

// TaskNames is what a lane actually schedules, derived from its tasks so a
// hand-maintained list cannot fall behind them.
func TaskNames(scheduled []tasks.Task) []string {
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}
