package walletsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
)

// Limits bounds how many windows one engine invocation may fetch per job. The
// recurring task uses WindowsPerRun and relies on its cycle to make progress;
// a wallet backfill wants the whole history now, so it gets a larger budget.
type Limits struct {
	WindowsPerRun   int
	BackfillWindows int
}

func DefaultLimits() Limits {
	return Limits{WindowsPerRun: 1, BackfillWindows: 50}
}

func (l Limits) withDefaults() Limits {
	if l.WindowsPerRun <= 0 {
		l.WindowsPerRun = 1
	}
	if l.BackfillWindows <= 0 {
		l.BackfillWindows = 50
	}
	return l
}

// Engine runs Source jobs: it owns cursor rows, idempotent ledger persistence
// and error recording. One engine instance is safe to share across sources.
type Engine struct {
	repos  *repositories.Repositories
	limits Limits
}

func NewEngine(repos *repositories.Repositories, limits Limits) *Engine {
	return &Engine{repos: repos, limits: limits.withDefaults()}
}

// RunOnce executes every job of src once, WindowsPerRun windows each. A
// failing job records its error on its cursor and does not stop the other
// jobs; the joined error is returned so the task logs the failures.
func (e *Engine) RunOnce(ctx context.Context, src Source) error {
	jobs, err := src.Jobs(ctx)
	if err != nil {
		return fmt.Errorf("enumerate %s jobs: %w", src.Provider(), err)
	}
	var errs []error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := e.runJob(ctx, src, job, e.limits.WindowsPerRun); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s %s: %w", src.Provider(), job.Stream, job.WalletAddress, err))
		}
	}
	return errors.Join(errs...)
}

// BackfillWallet runs only walletAddress's jobs, looping windows until each
// stream reports Done or the backfill budget is spent. Meant for the one-time
// task scheduled right after wallet creation: a fresh wallet has no cursors,
// so the first window starts from the beginning of history.
func (e *Engine) BackfillWallet(ctx context.Context, src Source, walletAddress string) error {
	jobs, err := src.Jobs(ctx)
	if err != nil {
		return fmt.Errorf("enumerate %s jobs: %w", src.Provider(), err)
	}
	var errs []error
	found := false
	for _, job := range jobs {
		if job.WalletAddress != walletAddress {
			continue
		}
		found = true
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := e.runJob(ctx, src, job, e.limits.BackfillWindows); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", src.Provider(), job.Stream, err))
		}
	}
	if !found {
		return fmt.Errorf("no %s sync jobs for wallet %s", src.Provider(), walletAddress)
	}
	return errors.Join(errs...)
}

func (e *Engine) runJob(ctx context.Context, src Source, job StreamJob, windowBudget int) error {
	tokenID := job.TokenID
	cur, err := e.repos.WalletSyncCursor.GetOrCreate(ctx, &models.WalletSyncCursor{
		Provider:      string(src.Provider()),
		Stream:        string(job.Stream),
		BlockchainID:  src.BlockchainID(),
		WalletID:      job.WalletID,
		WalletAddress: job.WalletAddress,
		TokenID:       &tokenID,
		TokenContract: job.TokenContract,
	})
	if err != nil {
		return err
	}

	for i := 0; i < windowBudget; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := src.FetchWindow(ctx, job, cursorOf(cur))
		if err != nil {
			_ = e.repos.WalletSyncCursor.RecordError(ctx, cur.ID, err.Error())
			return err
		}
		if err := e.persist(ctx, res.Movements); err != nil {
			_ = e.repos.WalletSyncCursor.RecordError(ctx, cur.ID, err.Error())
			return err
		}
		advance(cur, res.Next)
		if res.Done && cur.BackfillCompletedAt == nil {
			now := time.Now()
			cur.BackfillCompletedAt = &now
		}
		if err := e.repos.WalletSyncCursor.SaveProgress(ctx, cur); err != nil {
			return err
		}
		if res.Done {
			return nil
		}
	}
	return nil
}

// persist writes movements through the idempotent ledger insert: a nil error
// means recorded or already known (scanner/sync overlap), which is exactly the
// cursor-advance condition. Any real error stops the window so the cursor
// stays put and the rows are retried next run.
func (e *Engine) persist(ctx context.Context, movements []Movement) error {
	for _, m := range movements {
		now := time.Now()
		createdAt := now
		if m.BlockTime != nil {
			createdAt = *m.BlockTime
		}
		if err := e.repos.Transaction.CreateTransaction(ctx, &models.Transaction{
			ID:        uuid.New(),
			TxID:      m.TxID,
			TokenID:   m.TokenID,
			ToAddress: m.LedgerAddress,
			Amount:    m.Amount,
			Fee:       m.Fee,
			Type:      m.Type,
			CreatedAt: createdAt,
			UpdatedAt: now,
		}); err != nil {
			return fmt.Errorf("persist movement %s -> %s: %w", m.TxID, m.LedgerAddress, err)
		}
	}
	return nil
}

func cursorOf(cur *models.WalletSyncCursor) Cursor {
	return Cursor{
		LastBlockNumber:    cur.LastBlockNumber,
		LastBlockTimestamp: cur.LastBlockTimestamp,
		LastTxID:           cur.LastTxID,
		LastPageToken:      cur.LastPageToken,
	}
}

// advance merges next into cur. Block and timestamp positions are
// forward-only: a backfill task and the recurring task may interleave on one
// cursor row, and since persistence is idempotent the only harm a stale Next
// could do is regress progress — so it is simply not allowed to. Opaque
// tx-id/page-token positions have no ordering and overwrite when provided.
func advance(cur *models.WalletSyncCursor, next Cursor) {
	if next.LastBlockNumber != nil && (cur.LastBlockNumber == nil || *next.LastBlockNumber > *cur.LastBlockNumber) {
		v := *next.LastBlockNumber
		cur.LastBlockNumber = &v
	}
	if next.LastBlockTimestamp != nil && (cur.LastBlockTimestamp == nil || *next.LastBlockTimestamp > *cur.LastBlockTimestamp) {
		v := *next.LastBlockTimestamp
		cur.LastBlockTimestamp = &v
	}
	if next.LastTxID != nil {
		v := *next.LastTxID
		cur.LastTxID = &v
	}
	if next.LastPageToken != nil {
		v := *next.LastPageToken
		cur.LastPageToken = &v
	}
}
