package tron

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// flakyAssets fails a fixed number of times, then delegates to the real loader.
type flakyAssets struct {
	inner    AssetLoader
	failures int
	err      error
}

func (f *flakyAssets) LoadHistoryAssets(
	ctx context.Context, job historybackfill.Job,
) (AssetSnapshot, error) {
	if f.failures > 0 {
		f.failures--
		return AssetSnapshot{}, f.err
	}
	return f.inner.LoadHistoryAssets(ctx, job)
}

// TestATransientDatabaseErrorSchedulesARetryNotAFailure is the P1 regression
// against a real store: a PostgreSQL error from LoadHistoryAssets used to fall
// to the classifier's permanent arm and write history_sync_status='failed',
// retryable=false, so the wallet was unsweepable until an operator resumed it.
// It must consume one attempt, leave the wallet claimable, and let the next
// delivery finish the job.
func TestATransientDatabaseErrorSchedulesARetryNotAFailure(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	activateTronWallet(t, db, networkID, depositWalletID)
	ctx := context.Background()

	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	flaky := &flakyAssets{inner: loader, failures: 1, err: fmt.Errorf(
		"load history asset snapshot: %w", &pgconn.PgError{
			Severity: "FATAL", Code: "57P01",
			Message: "terminating connection due to administrator command",
		})}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	worker := newTronWorker(t, db, networkID, assetID, &stubDiscovery{}, &stubBlocks{}, flaky, config)

	handled, err := worker.RunOnce(ctx)
	if !handled || err == nil || !strings.Contains(err.Error(), "history_tron_database_unavailable") ||
		strings.Contains(err.Error(), "terminating connection") {
		t.Fatalf("first cycle = (%v, %v), want a redacted retry with code history_tron_database_unavailable",
			handled, err)
	}

	var job struct {
		Status       string
		AttemptCount int
		LastError    string
	}
	if err := db.Raw(`
		SELECT status, attempt_count, last_error FROM history_backfill_jobs
		WHERE deposit_wallet_id = ?
	`, depositWalletID).Scan(&job).Error; err != nil {
		t.Fatalf("read the job: %v", err)
	}
	if job.Status != "retry" || job.AttemptCount != 1 ||
		job.LastError != "history backfill failed with code history_tron_database_unavailable" {
		t.Fatalf("job after a database error = %+v, want retry/1 with the database code", job)
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusRunning ||
		deposit.HistorySyncFailureRetryable != nil || deposit.HistorySyncFailureCode != nil {
		t.Fatalf("wallet after a database error = %q retryable=%v code=%v, want running with no failure recorded",
			deposit.HistorySyncStatus, deposit.HistorySyncFailureRetryable, deposit.HistorySyncFailureCode)
	}

	// The retry is due after one millisecond of database time; the next
	// delivery that claims it must complete the wallet.
	for deadline := time.Now().Add(10 * time.Second); ; {
		handled, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatalf("second cycle: %v", err)
		}
		if handled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the retried job was never claimable again")
		}
	}
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("re-read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("wallet after the retry = %q, want completed", deposit.HistorySyncStatus)
	}
}
