package historybackfill

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// FreshnessProbe judges a deposit address as it stood at its wallet's floor, the scanner's position when the wallet
// was created: everything after the floor, a first deposit included, is the scanner's to record. nil means fresh;
// UsedBefore is the verdict against; any other error is a wait.
type FreshnessProbe interface {
	Fresh(ctx context.Context, address string, floor int64) error
}

// Every family's verdict against: credited as any other, never swept automatically, an operator decides.
const UsedBeforeCode = "history_address_used_before"

const usedBeforeMessage = "Used before Fiatless: this address had activity on the network before Fiatless created " +
	"it. Deposits are credited; it is not swept automatically."

func UsedBefore(cause error) error {
	return &SafeError{Code: UsedBeforeCode, PublicMessage: usedBeforeMessage, Cause: cause}
}

// A node that cannot answer yet: the wallet stays uncertified, charged nothing, and is asked again next pass.
func ProbeUnavailable(ctx context.Context, prefix string, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return BackPressure(prefix+"_node_unavailable", cause)
}

// Each wallet is read, probed with no transaction open and settled in its own short one, so a creation or a block
// write never waits on a node. A probe that waits stops the network's pass: the node answers no other wallet either.
func certifyDepositWallets(
	ctx context.Context, db *gorm.DB, network uuid.UUID, probe FreshnessProbe, budget int,
) (int, int, error) {
	var wallets []struct {
		ID      uuid.UUID `gorm:"column:id"`
		Address string    `gorm:"column:address"`
		Floor   *int64    `gorm:"column:history_floor_position"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT id, address, history_floor_position
		  FROM deposit_wallets
		 WHERE blockchain_id = ? AND status = 'active' AND history_sync_status = 'pending' AND address IS NOT NULL
		 ORDER BY history_enrollment_attempts, created_at, id
		 LIMIT ?
	`, network, budget).Scan(&wallets).Error; err != nil {
		return 0, 0, fmt.Errorf("read deposit wallets for the freshness probe: %w", err)
	}
	certified, failed := 0, 0
	var failures []error
	for _, wallet := range wallets {
		if err := ctx.Err(); err != nil {
			return certified, failed, errors.Join(append(failures, err)...)
		}
		var verdict error
		if wallet.Floor == nil || *wallet.Floor <= 0 {
			// No creation point to judge it at: an address enrolled from before floors, or a clamped empty read.
			verdict = UsedBefore(fmt.Errorf("deposit wallet %s has no creation floor", wallet.ID))
		} else {
			verdict = probe.Fresh(ctx, wallet.Address, *wallet.Floor)
		}
		if ctx.Err() != nil {
			return certified, failed, errors.Join(append(failures, ctx.Err())...)
		}
		subject := enrollmentSubject{table: "deposit_wallets", id: wallet.ID, network: network}
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return settleFreshness(tx, subject, verdict)
		}); err != nil {
			return certified, failed, errors.Join(append(failures, err)...)
		}
		if verdict == nil {
			certified++
			continue
		}
		failed++
		// A verdict is an outcome the wallet row names; only a probe that could not finish fails the task.
		_, retryable, waiting := enrollmentFailureCode(verdict)
		if retryable {
			failures = append(failures, fmt.Errorf("probe deposit wallet %s: %w", wallet.ID, verdict))
		}
		if waiting {
			break
		}
	}
	return certified, failed, errors.Join(failures...)
}

// Only a wallet still pending moves: another replica's verdict, or a deactivation, wins.
func settleFreshness(tx *gorm.DB, subject enrollmentSubject, verdict error) error {
	if verdict != nil {
		return recordEnrollmentFailure(tx, subject, verdict, DefaultEnrollmentMaxAttempts)
	}
	now, err := dbclock.Wall(tx)
	if err != nil {
		return err
	}
	if _, err := subject.row().update(tx, `history_sync_status = 'completed',
		    history_sync_completed_at = ?,
		    history_enrollment_attempts = 0,
		    history_enrollment_error = NULL,
		    history_enrollment_error_at = NULL`, []any{historyTime(now)}, now,
		"history_sync_status = 'pending'"); err != nil {
		return fmt.Errorf("certify deposit wallet %s as fresh: %w", subject.id, err)
	}
	return nil
}
