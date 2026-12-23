package outbound

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Spent attempts, one spelling for the reaper and the lanes alike: payout.failed carries it as failure.code.
const AttemptsExhaustedCode = "attempts_exhausted"

// Safe only on proof that nothing the withdrawal signed can pay anyone. It answers how many holds went back; a fence
// leaves those another claim took.
func ReleaseHolds(tx *gorm.DB, withdrawalID uuid.UUID, owner, reason string, fence ...int64) (int64, error) {
	var claim *int64
	if len(fence) > 0 {
		claim = &fence[0]
	}
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?,
		       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
		   AND withdrawal_fencing_token = COALESCE(?::bigint, withdrawal_fencing_token)
	`, reason, owner, withdrawalID, claim)
	if released.Error != nil {
		return 0, fmt.Errorf("release the stranded holds: %w", released.Error)
	}
	return released.RowsAffected, nil
}

// Only with proof nothing landed: the generic reaper skips signed withdrawals, so the lane with the proof closes it.
func FailExhausted(tx *gorm.DB, withdrawalID uuid.UUID, fence int64, owner string) error {
	if _, err := ReleaseHolds(tx, withdrawalID, owner, AttemptsExhaustedCode); err != nil {
		return err
	}
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?,
		       failure_message = 'every delivery attempt was spent and no signed transaction reached the chain',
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
	return SupersedeByProof(tx, withdrawalID, owner, AttemptsExhaustedCode)
}

// Needs the chain's proof that nothing it signed can pay anyone; the caller releases the holds.
// ck_withdrawals_prebroadcast refuses a queued row that still carries a hash.
func RequeueSigning(
	tx *gorm.DB, withdrawalID uuid.UUID, fence int64, retryDelay time.Duration, owner, reason string,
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
	return SupersedeByProof(tx, withdrawalID, owner, reason)
}

// Recover may be nil: Bitcoin recovers inside its own sign-and-send.
type Loops struct {
	Chain string
	// Must outlive lease acquisition plus the send, or a slow node looks like a hung task.
	BroadcastTimeout time.Duration
	PollInterval     time.Duration
	ProcessNext      func(context.Context) error
	Recover          func(context.Context) error
	Settle           func(context.Context) error
}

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

func TaskNames(scheduled []tasks.Task) []string {
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}
