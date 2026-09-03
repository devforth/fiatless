package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrHistoryNotFailed reports that the wallet's history is not in the failed
// state. It is a refusal rather than a no-op success, for the same reason
// ClearHalt refuses a checkpoint that is not halted: an operator resuming a
// wallet they did not diagnose should learn that the failure they were told
// about is not there.
var ErrHistoryNotFailed = errors.New("wallet history is not in the failed state")

// HistoryNetworkStatus is one network's history lane, counted.
type HistoryNetworkStatus struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Network      string    `gorm:"column:network"`
	Pending      int64     `gorm:"column:pending"`
	Running      int64     `gorm:"column:running"`
	Completed    int64     `gorm:"column:completed"`
	Failed       int64     `gorm:"column:failed"`
	// Retrying counts wallets whose stream is between attempts. It is read from
	// the JOB rather than the wallet because the wallet has no such state: a
	// retrying wallet reads as 'pending' or 'running' exactly like one that has
	// never been touched, which is what made a lane stuck in a retry loop
	// indistinguishable from a lane with nothing to do.
	Retrying int64 `gorm:"column:retrying"`
	// Dead counts streams that exhausted their attempt budget.
	Dead int64 `gorm:"column:dead"`
}

// HistoryFailure is one wallet an operator has to decide about.
type HistoryFailure struct {
	DepositWalletID uuid.UUID `gorm:"column:id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	Address         string    `gorm:"column:address"`
	FailureCode     string    `gorm:"column:history_sync_failure_code"`
	FailureMessage  string    `gorm:"column:history_sync_failure_message"`
	LastError       *string   `gorm:"column:last_error"`
}

// HistoryStatus is the whole observable state of the history lanes.
type HistoryStatus struct {
	Networks []HistoryNetworkStatus
	Failures []HistoryFailure
}

// ReadHistoryStatus counts every history state and lists the wallets that need a
// human.
//
// It exists because the failure mode of this lane is silence. A wallet whose
// history never completes is not an error anywhere: no task looks unhealthy, no
// log line repeats, and the only symptom is that the consolidation queries —
// which require history_sync_status = 'completed' — quietly skip the address.
// A deployment can therefore run a full sweep schedule, consolidate nothing, and
// look entirely healthy.
func ReadHistoryStatus(ctx context.Context, db *gorm.DB) (HistoryStatus, error) {
	var status HistoryStatus
	if db == nil || ctx == nil {
		return status, errors.New("history status requires a database and context")
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT deposit.blockchain_id,
		       blockchain.name AS network,
		       COUNT(*) FILTER (WHERE deposit.history_sync_status = 'pending')   AS pending,
		       COUNT(*) FILTER (WHERE deposit.history_sync_status = 'running')   AS running,
		       COUNT(*) FILTER (WHERE deposit.history_sync_status = 'completed') AS completed,
		       COUNT(*) FILTER (WHERE deposit.history_sync_status = 'failed')    AS failed,
		       COUNT(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM history_backfill_jobs job
		           WHERE job.deposit_wallet_id = deposit.id
		             AND job.job_protocol = 1 AND job.status = 'retry'
		       )) AS retrying,
		       COUNT(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM history_backfill_jobs job
		           WHERE job.deposit_wallet_id = deposit.id
		             AND job.job_protocol = 1 AND job.status = 'dead'
		       )) AS dead
		FROM deposit_wallets AS deposit
		JOIN blockchains AS blockchain ON blockchain.id = deposit.blockchain_id
		WHERE deposit.status = 'active'
		GROUP BY deposit.blockchain_id, blockchain.name
		ORDER BY blockchain.name
	`).Scan(&status.Networks).Error; err != nil {
		return HistoryStatus{}, fmt.Errorf("count wallet history states: %w", err)
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT deposit.id, deposit.blockchain_id, deposit.address,
		       deposit.history_sync_failure_code, deposit.history_sync_failure_message,
		       (
		           SELECT job.last_error FROM history_backfill_jobs job
		           WHERE job.deposit_wallet_id = deposit.id AND job.job_protocol = 1
		           ORDER BY job.generation DESC, job.created_at DESC
		           LIMIT 1
		       ) AS last_error
		FROM deposit_wallets AS deposit
		WHERE deposit.status = 'active' AND deposit.history_sync_status = 'failed'
		ORDER BY deposit.blockchain_id, deposit.created_at
		LIMIT 200
	`).Scan(&status.Failures).Error; err != nil {
		return HistoryStatus{}, fmt.Errorf("list failed wallet histories: %w", err)
	}
	return status, nil
}

// ResumeHistoryRequest identifies the wallet and the human accountable.
type ResumeHistoryRequest struct {
	DepositWalletID uuid.UUID
	Operator        string
	Reason          string
}

// ResumeHistoryResult describes what was actually resumed.
type ResumeHistoryResult struct {
	DepositWalletID uuid.UUID
	BlockchainID    uuid.UUID
	Address         string
	FailureCode     string
	FailureMessage  string
	AuditEventID    uuid.UUID
}

// ResumeWalletHistory returns a failed wallet to the history queue.
//
// Failure is otherwise terminal, and terminal in the worst way: the wallet's own
// row says 'failed', the worker's claim query selects only ('pending','running'),
// and migration 8's trigger refuses every UPDATE to a terminal job with
// `terminal history backfill jobs are immutable; create a new generation`. So
// nothing in the running system can ever look at that address again, and no
// consolidation ever will either. The lane had no supported way forward at all.
//
// This is the whole forward path, and it is deliberately the SMALLEST one: it
// clears the wallet's failure state and nothing else. The running chain module's
// enrollment pass then re-enqueues it through the same composed activation plan
// that handles a brand new wallet — freezing a fresh boundary at the current
// checkpoint and taking the next generation. Composing an activation plan here
// would mean this CLI held a second, drifting copy of every chain's history
// contract; leaving it to the service means an operator can only ever resume a
// wallet on a chain whose lane is actually running.
//
// Re-importing the overlap between the old boundary and the new one is free:
// canonical rows are keyed by chain identity, so the second import of a
// transaction is recognised rather than duplicated.
func ResumeWalletHistory(
	ctx context.Context, db *gorm.DB, request ResumeHistoryRequest,
) (ResumeHistoryResult, error) {
	var result ResumeHistoryResult
	if db == nil || ctx == nil {
		return result, errors.New("resume wallet history requires a database and context")
	}
	if request.DepositWalletID == uuid.Nil {
		return result, errors.New("resume wallet history requires a deposit wallet id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("resume wallet history requires both an operator and a reason")
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ID             uuid.UUID `gorm:"column:id"`
			BlockchainID   uuid.UUID `gorm:"column:blockchain_id"`
			Address        string    `gorm:"column:address"`
			Status         string    `gorm:"column:status"`
			SyncStatus     string    `gorm:"column:history_sync_status"`
			FailureCode    *string   `gorm:"column:history_sync_failure_code"`
			FailureMessage *string   `gorm:"column:history_sync_failure_message"`
		}
		selected := tx.Raw(`
			SELECT id, blockchain_id, address, status, history_sync_status,
			       history_sync_failure_code, history_sync_failure_message
			FROM deposit_wallets
			WHERE id = ?
			FOR UPDATE
		`, request.DepositWalletID).Scan(&current)
		if selected.Error != nil {
			return fmt.Errorf("lock deposit wallet for history resume: %w", selected.Error)
		}
		if selected.RowsAffected == 0 || current.ID == uuid.Nil {
			return fmt.Errorf("deposit wallet %s does not exist", request.DepositWalletID)
		}
		if current.Status != "active" {
			return fmt.Errorf("deposit wallet %s is %s, not active", current.ID, current.Status)
		}
		if current.SyncStatus != "failed" {
			return fmt.Errorf("%w: it is %s", ErrHistoryNotFailed, current.SyncStatus)
		}

		// Every failure column must clear together: migration 1's CHECK ties the
		// status to exactly which of them are populated, so a partial reset is
		// refused by the database rather than left half-repaired.
		updated := tx.Exec(`
			UPDATE deposit_wallets
			SET history_sync_status = 'pending',
			    history_sync_failure_code = NULL,
			    history_sync_failure_message = NULL,
			    history_sync_failure_retryable = NULL,
			    history_sync_completed_at = NULL,
			    updated_at = clock_timestamp()
			WHERE id = ? AND history_sync_status = 'failed'
		`, current.ID)
		if updated.Error != nil {
			return fmt.Errorf("resume deposit wallet history: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return errors.New("deposit wallet history state changed concurrently")
		}

		result = ResumeHistoryResult{
			DepositWalletID: current.ID, BlockchainID: current.BlockchainID,
			Address:        current.Address,
			FailureCode:    derefString(current.FailureCode),
			FailureMessage: derefString(current.FailureMessage),
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: request.Operator, Action: "history.resume",
			TargetType: "deposit_wallet", TargetID: current.ID.String(),
			Before: map[string]any{
				"history_sync_status":          "failed",
				"history_sync_failure_code":    result.FailureCode,
				"history_sync_failure_message": result.FailureMessage,
			},
			After:    map[string]any{"history_sync_status": "pending"},
			Metadata: map[string]any{"reason": request.Reason, "blockchain_id": current.BlockchainID},
		})
		if err != nil {
			return err
		}
		result.AuditEventID = auditID
		return nil
	})
	if err != nil {
		return ResumeHistoryResult{}, err
	}
	return result, nil
}

// runHistoryStatus prints every history state, including the two that have no
// column of their own: retrying and dead.
func runHistoryStatus(ctx context.Context, db *gorm.DB, output io.Writer) error {
	status, err := ReadHistoryStatus(ctx, db)
	if err != nil {
		return err
	}
	if len(status.Networks) == 0 {
		fmt.Fprintln(output, "no active deposit wallets exist yet")
		return nil
	}
	fmt.Fprintf(output, "%-28s %9s %9s %9s %9s %9s %9s\n",
		"NETWORK", "PENDING", "RUNNING", "RETRYING", "COMPLETED", "FAILED", "DEAD")
	for _, network := range status.Networks {
		fmt.Fprintf(output, "%-28s %9d %9d %9d %9d %9d %9d\n",
			network.Network, network.Pending, network.Running, network.Retrying,
			network.Completed, network.Failed, network.Dead)
	}
	if len(status.Failures) == 0 {
		fmt.Fprint(output, `
No wallet history has failed. Wallets still at 'pending' are either waiting for
their chain's history lane or have no lane composed at all — only a 'completed'
wallet is ever consolidated.
`)
		return nil
	}
	fmt.Fprintf(output, "\n%d wallet(s) need an operator decision:\n\n", len(status.Failures))
	for _, failure := range status.Failures {
		fmt.Fprintf(output, "  %s  %s\n    %s: %s\n",
			failure.DepositWalletID, failure.Address,
			failure.FailureCode, failure.FailureMessage)
		if failure.LastError != nil && strings.TrimSpace(*failure.LastError) != "" {
			fmt.Fprintf(output, "    last job error: %s\n", *failure.LastError)
		}
	}
	fmt.Fprint(output, `
Fix the cause first — a provider-completeness refusal means the configured node
cannot serve this wallet's whole range, and resuming against the same node
fails again. Then:

  fiatless history-resume -wallet <uuid> -operator <name> -reason <text>
`)
	return nil
}

func runHistoryResume(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("history-resume", flag.ContinueOnError)
	set.SetOutput(output)
	wallet := set.String("wallet", "", "deposit wallet id whose history failed")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why the failure is safe to retry")
	if err := set.Parse(args); err != nil {
		return err
	}
	id, err := uuid.Parse(*wallet)
	if err != nil {
		return fmt.Errorf("-wallet must be a deposit wallet uuid: %w", err)
	}

	result, err := ResumeWalletHistory(ctx, db, ResumeHistoryRequest{
		DepositWalletID: id, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		if errors.Is(err, ErrHistoryNotFailed) {
			return fmt.Errorf("%w — nothing was changed; run `fiatless history` to "+
				"confirm you have the right wallet", err)
		}
		return err
	}

	fmt.Fprintf(output, `resumed wallet history for %s (chain %s)
  address:      %s
  cleared code: %s
  cleared note: %s
  audit event:  %s

The wallet is back at history_sync_status='pending'. The running chain module's
history task enrolls it on its next cycle, at a fresh boundary and the next
generation; if that chain's lane is not running, nothing will pick it up.
`, result.DepositWalletID, result.BlockchainID, result.Address,
		result.FailureCode, result.FailureMessage, result.AuditEventID)
	return nil
}
