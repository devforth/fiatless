package tron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// Allocation runs the history hook in its own transaction, and the hook refuses a stale checkpoint. That refusal used
// to spend the wallet's attempts: about 20 minutes of a stale scanner failed every new deposit wallet for good and
// burned its external id. Now it spends none, and the wallet is handed its address once the scanner is back.
func TestAStaleScannerNeverFailsANewWalletsAllocation(t *testing.T) {
	// The API creates every deposit wallet with max_attempts 10 (repositories/external_api.go).
	const apiMaxAttempts = 10
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	// Nine attempts already spent on other causes: the stale scanner meets the wallet's last one.
	testutil.MustExec(t, db, `UPDATE deposit_wallets SET max_attempts = ?, attempt_count = ? WHERE id = ?`,
		apiMaxAttempts, apiMaxAttempts-1, depositWalletID)
	seedTronLiveCheckpoint(t, db, networkID)
	// Scanner.fail on a step that did not finish.
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints
		SET scanner_stale = true, last_error = 'read_heads_failed' WHERE blockchain_id = ?`, networkID)

	type walletRow struct {
		Status       string  `gorm:"column:status"`
		AttemptCount int     `gorm:"column:attempt_count"`
		MaxAttempts  int     `gorm:"column:max_attempts"`
		Address      *string `gorm:"column:address"`
		LastError    *string `gorm:"column:last_error"`
	}
	read := func() walletRow {
		t.Helper()
		var row walletRow
		if err := db.Raw(`SELECT status, attempt_count, max_attempts, address, last_error
			FROM deposit_wallets WHERE id = ?`, depositWalletID).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	run := func(until func() bool) {
		t.Helper()
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5))
			if err != nil {
				t.Fatal(err)
			}
			store, err := walletallocation.NewSQLStore(runtime, enqueuer)
			if err != nil {
				t.Fatal(err)
			}
			allocator, err := walletallocation.NewManagerAllocator(networkID, "tron_base58",
				func(context.Context, uuid.UUID) (string, error) { return walletAddress, nil })
			if err != nil {
				t.Fatal(err)
			}
			registry, err := walletallocation.NewRegistry(allocator)
			if err != nil {
				t.Fatal(err)
			}
			worker, err := walletallocation.NewWorker(store, registry, walletallocation.Config{Enabled: true,
				WorkerID: "allocation-test", RetryBaseDelay: time.Millisecond, RetryMaximumDelay: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(20 * time.Second); !until(); time.Sleep(2 * time.Millisecond) {
				if _, err := worker.RunOnce(context.Background()); err != nil {
					t.Fatalf("an allocation cycle failed on a scanner that is behind: %v", err)
				}
				if time.Now().After(deadline) {
					t.Fatalf("the wallet is %+v", read())
				}
			}
		})
	}

	run(func() bool { return read().AttemptCount >= 3*apiMaxAttempts })
	stale := read()
	if stale.Status != string(models.DepositWalletStatusQueued) || stale.Address != nil ||
		stale.MaxAttempts-stale.AttemptCount != 1 ||
		stale.LastError == nil || *stale.LastError != "wallet allocation failed with code history_checkpoint_unavailable" {
		t.Fatalf("after %d refused attempts the wallet is %+v, want it queued, its one attempt left still left, "+
			"and the checkpoint named", stale.AttemptCount, stale)
	}

	// The scanner's next good step.
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints
		SET scanner_stale = false, last_error = NULL, last_successful_scan_at = clock_timestamp()
		WHERE blockchain_id = ?`, networkID)
	run(func() bool { return read().Status != string(models.DepositWalletStatusQueued) })
	var jobs int64
	if err := db.Raw(`SELECT count(*) FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		depositWalletID).Scan(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if active := read(); active.Status != string(models.DepositWalletStatusActive) || active.Address == nil || jobs != 1 {
		t.Fatalf("once the scanner is back the wallet is %+v with %d history job(s), want active with its address "+
			"and one job", active, jobs)
	}
}
