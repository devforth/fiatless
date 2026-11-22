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

	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
)

var ErrHistoryNotFailed = errors.New("wallet history is not in the failed state")

var ErrHistoryNeverFresh = errors.New("the address failed the freshness check, so no walk can certify it")

type HistoryNetworkStatus struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Network      string    `gorm:"column:network"`
	Pending      int64     `gorm:"column:pending"`
	Running      int64     `gorm:"column:running"`
	Completed    int64     `gorm:"column:completed"`
	Failed       int64     `gorm:"column:failed"`
	// Read from the jobs: the wallet has no retry state, and a retry loop would look idle.
	Retrying int64 `gorm:"column:retrying"`
	Dead     int64 `gorm:"column:dead"`
}

// For a main wallet the id is its wallet_meta row.
type HistoryFailure struct {
	DepositWalletID uuid.UUID `gorm:"column:id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	Address         string    `gorm:"column:address"`
	FailureCode     string    `gorm:"column:history_sync_failure_code"`
	FailureMessage  string    `gorm:"column:history_sync_failure_message"`
	LastError       *string   `gorm:"column:last_error"`
	MainWallet      bool      `gorm:"column:is_main_wallet"`
}

type HistoryStatus struct {
	Networks []HistoryNetworkStatus
	Failures []HistoryFailure
}

// This lane fails silently: a wallet whose history never completes is skipped by every sweep query.
func ReadHistoryStatus(ctx context.Context, db *gorm.DB) (HistoryStatus, error) {
	var status HistoryStatus
	if db == nil || ctx == nil {
		return status, errors.New("history status requires a database and context")
	}
	// Deposit wallets plus each main wallet: the treasury is walked by the same lane and fails the same way.
	const historySubjects = `
		subject AS (
		    SELECT deposit.id, deposit.blockchain_id, deposit.wallet_id, deposit.address,
		           deposit.history_sync_status, deposit.history_sync_failure_code,
		           deposit.history_sync_failure_message, deposit.created_at,
		           false AS is_main_wallet
		    FROM deposit_wallets AS deposit
		    WHERE deposit.status = 'active'
		    UNION ALL
		    SELECT meta.id, meta.blockchain_id, wallet.id, meta.main_wallet,
		           meta.history_sync_status, meta.history_sync_failure_code,
		           meta.history_sync_failure_message, wallet.created_at,
		           true AS is_main_wallet
		    FROM wallet_meta AS meta
		    JOIN wallets AS wallet
		      ON wallet.meta_id = meta.id
		     AND wallet.address = meta.main_wallet
		     AND wallet."index" = 0
		)`
	if err := db.WithContext(ctx).Raw(`
		WITH ` + historySubjects + `
		SELECT subject.blockchain_id,
		       blockchain.name AS network,
		       COUNT(*) FILTER (WHERE subject.history_sync_status = 'pending')   AS pending,
		       COUNT(*) FILTER (WHERE subject.history_sync_status = 'running')   AS running,
		       COUNT(*) FILTER (WHERE subject.history_sync_status = 'completed') AS completed,
		       COUNT(*) FILTER (WHERE subject.history_sync_status = 'failed')    AS failed,
		       COUNT(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM history_backfill_jobs job
		           WHERE job.wallet_id = subject.wallet_id
		             AND job.job_protocol = 1 AND job.status = 'retry'
		       )) AS retrying,
		       COUNT(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM history_backfill_jobs job
		           WHERE job.wallet_id = subject.wallet_id
		             AND job.job_protocol = 1 AND job.status = 'dead'
		             AND NOT EXISTS (
		                 SELECT 1 FROM history_backfill_jobs newer
		                 WHERE newer.wallet_id = job.wallet_id AND newer.provider = job.provider
		                   AND newer.stream = job.stream AND newer.generation > job.generation)
		       )) AS dead
		FROM subject
		JOIN blockchains AS blockchain ON blockchain.id = subject.blockchain_id
		GROUP BY subject.blockchain_id, blockchain.name
		ORDER BY blockchain.name
	`).Scan(&status.Networks).Error; err != nil {
		return HistoryStatus{}, fmt.Errorf("count wallet history states: %w", err)
	}
	if err := db.WithContext(ctx).Raw(`
		WITH ` + historySubjects + `
		SELECT subject.id, subject.blockchain_id, subject.address,
		       subject.history_sync_failure_code, subject.history_sync_failure_message,
		       subject.is_main_wallet,
		       (
		           SELECT job.last_error FROM history_backfill_jobs job
		           WHERE job.wallet_id = subject.wallet_id AND job.job_protocol = 1
		           ORDER BY job.generation DESC, job.created_at DESC
		           LIMIT 1
		       ) AS last_error
		FROM subject
		WHERE subject.history_sync_status = 'failed'
		ORDER BY subject.blockchain_id, subject.is_main_wallet DESC, subject.created_at
		LIMIT 200
	`).Scan(&status.Failures).Error; err != nil {
		return HistoryStatus{}, fmt.Errorf("list failed wallet histories: %w", err)
	}
	return status, nil
}

type ResumeHistoryRequest struct {
	DepositWalletID uuid.UUID
	Operator        string
	Reason          string
}

type ResumeHistoryResult struct {
	DepositWalletID uuid.UUID
	BlockchainID    uuid.UUID
	Address         string
	FailureCode     string
	FailureMessage  string
	AuditEventID    uuid.UUID
	MainWallet      bool
	CancelledJobs   int64
}

// Clears only the wallet's failure; the chain module's enrollment pass re-enqueues it, so no chain's
// history contract is copied here. Re-importing the overlap is free: canonical rows key on chain identity.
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
	request.Operator, request.Reason = strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(request.Operator, request.Reason, 200); refusal != "" {
		return result, errors.New("resume wallet history: " + refusal)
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
		table, targetType, stamp := "deposit_wallets", "deposit_wallet", ", updated_at = clock_timestamp()"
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
			// The main wallet's row, which has no status of its own and no updated_at.
			table, targetType, stamp = "wallet_meta", "main_wallet", ""
			selected = tx.Raw(`
				SELECT id, blockchain_id, main_wallet AS address, 'active' AS status,
				       history_sync_status, history_sync_failure_code, history_sync_failure_message
				FROM wallet_meta
				WHERE id = ?
				FOR UPDATE
			`, request.DepositWalletID).Scan(&current)
			if selected.Error != nil {
				return fmt.Errorf("lock main wallet for history resume: %w", selected.Error)
			}
			if selected.RowsAffected == 0 || current.ID == uuid.Nil {
				return fmt.Errorf("no deposit wallet or main wallet %s exists", request.DepositWalletID)
			}
		}
		if current.Status != "active" {
			return fmt.Errorf("deposit wallet %s is %s, not active", current.ID, current.Status)
		}
		if current.SyncStatus != "failed" {
			return fmt.Errorf("%w: it is %s", ErrHistoryNotFailed, current.SyncStatus)
		}
		// Owner rule: an address that failed the freshness check is never treated as fresh; the Count covers it.
		switch code := derefString(current.FailureCode); code {
		case historyevm.NodeStateNonceNonzeroCode, historyevm.NodeStateCodePresentCode:
			return fmt.Errorf("%w (%s)", ErrHistoryNeverFresh, code)
		}

		// Every failure column clears together: the CHECK ties the status to which of them are populated.
		updated := tx.Exec(`
			UPDATE `+table+`
			SET history_sync_status = 'pending',
			    history_sync_failure_code = NULL,
			    history_sync_failure_message = NULL,
			    history_sync_failure_retryable = NULL,
			    history_sync_completed_at = NULL`+stamp+`
			WHERE id = ? AND history_sync_status = 'failed'
		`, current.ID)
		if updated.Error != nil {
			return fmt.Errorf("resume wallet history: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return errors.New("wallet history state changed concurrently")
		}
		// Cancel the failed generation's live jobs: claimed before the enrollment pass opens a fresh one,
		// they would fail the wallet again against the dead stream.
		cancelled := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = 'cancelled', completed_at = clock_timestamp(),
			    lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			    next_attempt_at = NULL,
			    last_error = 'superseded by a history resume', last_error_at = clock_timestamp(),
			    updated_at = clock_timestamp()
			WHERE job_protocol = 1
			  AND status NOT IN ('completed', 'failed', 'dead', 'cancelled')
			  AND (deposit_wallet_id = ?
			       OR (deposit_wallet_id IS NULL
			           AND wallet_id IN (SELECT id FROM wallets WHERE meta_id = ?)))
		`, current.ID, current.ID)
		if cancelled.Error != nil {
			return fmt.Errorf("cancel the failed generation's live jobs: %w", cancelled.Error)
		}

		result = ResumeHistoryResult{
			DepositWalletID: current.ID, BlockchainID: current.BlockchainID,
			Address:        current.Address,
			FailureCode:    derefString(current.FailureCode),
			FailureMessage: derefString(current.FailureMessage),
			MainWallet:     table == "wallet_meta",
			CancelledJobs:  cancelled.RowsAffected,
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: request.Operator, Action: "history.resume",
			TargetType: targetType, TargetID: current.ID.String(),
			Before: map[string]any{
				"history_sync_status":          "failed",
				"history_sync_failure_code":    result.FailureCode,
				"history_sync_failure_message": result.FailureMessage,
			},
			After: map[string]any{"history_sync_status": "pending"},
			Metadata: map[string]any{
				"reason": request.Reason, "blockchain_id": current.BlockchainID,
				"cancelled_jobs": result.CancelledJobs,
			},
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
	// No history certifies such a treasury: its next step is the Count, never history-resume.
	var decisions, uncountable []HistoryFailure
	for _, failure := range status.Failures {
		if failure.FailureCode == historybackfill.MainWalletUncertifiableCode {
			uncountable = append(uncountable, failure)
		} else {
			decisions = append(decisions, failure)
		}
	}
	if len(uncountable) > 0 {
		networks := map[uuid.UUID]string{}
		for _, network := range status.Networks {
			networks[network.BlockchainID] = network.Network
		}
		fmt.Fprintf(output, "\n%d treasury(ies) whose history the network cannot prove:\n\n", len(uncountable))
		for _, failure := range uncountable {
			fmt.Fprintf(output, "  %s  %s  (main wallet %s)\n", networks[failure.BlockchainID], failure.Address,
				failure.DepositWalletID)
		}
		fmt.Fprint(output, `
The first Count sets each one's starting balance; after it, top-ups count by
themselves. In the console, open Blockchains, then the network, and press
Start counting (or Count, where the funding shows as not counted) beside each
of its assets. history-resume cannot help: this is how the network is.
`)
	}
	if len(decisions) == 0 {
		return nil
	}
	fmt.Fprintf(output, "\n%d wallet(s) need an operator decision:\n\n", len(decisions))
	for _, failure := range decisions {
		kind := ""
		if failure.MainWallet {
			kind = "  (main wallet)"
		}
		fmt.Fprintf(output, "  %s  %s%s\n    %s: %s\n",
			failure.DepositWalletID, failure.Address, kind,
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
	wallet := set.String("wallet", "", "deposit wallet id, or a main wallet's id as `fiatless history` lists it, whose history failed")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why the failure is safe to retry")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	who, err := terminalOperator(*operator)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(*wallet)
	if err != nil {
		return fmt.Errorf("-wallet must be a deposit wallet uuid: %w", err)
	}

	result, err := ResumeWalletHistory(ctx, db, ResumeHistoryRequest{
		DepositWalletID: id, Operator: who, Reason: *reason,
	})
	if err != nil {
		if errors.Is(err, ErrHistoryNotFailed) {
			return fmt.Errorf("%w — nothing was changed; run `fiatless history` to "+
				"confirm you have the right wallet", err)
		}
		return err
	}

	kind := "wallet"
	if result.MainWallet {
		kind = "main wallet"
	}
	fmt.Fprintf(output, `resumed %s history for %s (chain %s)
  address:      %s
  cleared code: %s
  cleared note: %s
  cancelled:    %d live job(s) of the failed generation
  audit event:  %s

The wallet is back at history_sync_status='pending'. The running chain module's
history task enrolls it on its next cycle, at a fresh boundary and the next
generation; if that chain's lane is not running, nothing will pick it up.
`, kind, result.DepositWalletID, result.BlockchainID, result.Address,
		result.FailureCode, result.FailureMessage, result.CancelledJobs, result.AuditEventID)
	return nil
}
