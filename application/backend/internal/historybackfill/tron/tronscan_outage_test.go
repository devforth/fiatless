package tron

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const tronscanNamed = `the Tronscan request to TRONSCAN_BASE_URL (host "127.0.0.1") failed; check that setting and TRONSCAN_API_KEY`

// Node hiccups leave the job one attempt; a Tronscan outage three times its whole budget then spends nothing and fails
// no cycle, and the wallet completes once Tronscan answers.
func TestATronscanOutageLongerThanTheBudgetSpendsNoAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	enrollTronWallet(t, db, networkID, depositWalletID)

	const naming, refusing, answering = 0, 1, 2
	var phase atomic.Int32
	var refused atomic.Int64
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case phase.Load() != refusing && r.URL.Path == "/api/block":
			_, _ = w.Write([]byte(`{"data":[{"number":1000}]}`))
		case phase.Load() == naming:
			_, _ = w.Write([]byte(`{"total":1,"rangeTotal":1,"data":[{"block":900}]}`))
		case phase.Load() == refusing:
			refused.Add(1)
			http.Error(w, `{"Error":"request rate exceeded"}`, http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"total":0,"rangeTotal":0,"data":[]}`))
		}
	}))
	defer index.Close()
	discovery, err := NewTronscanDiscovery(tronscan.NewClient(index.URL, "key-secret", 0, nil), tronscanNamed)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	worker := newTronWorker(t, db, networkID, assetID, discovery,
		&stubBlocks{err: errors.New("GetBlockByNum2: node unavailable")}, loader, config)
	ctx := context.Background()

	type jobRow struct {
		Status       string
		AttemptCount int
		MaxAttempts  int
		LastError    string
	}
	readJob := func() jobRow {
		t.Helper()
		var job jobRow
		if err := db.Raw(`
			SELECT status, attempt_count, max_attempts, COALESCE(last_error, '') AS last_error
			FROM history_backfill_jobs WHERE deposit_wallet_id = ?
		`, depositWalletID).Scan(&job).Error; err != nil {
			t.Fatalf("read the job: %v", err)
		}
		return job
	}
	readWallet := func() models.DepositWallet {
		t.Helper()
		var deposit models.DepositWallet
		if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
			t.Fatalf("read the deposit wallet: %v", err)
		}
		return deposit
	}
	// One cycle: whether a job was due, and whether the cycle failed.
	cycle := func(deadline time.Time, what string) (bool, error) {
		t.Helper()
		handled, err := worker.RunOnce(ctx)
		if !handled {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the job %+v stopped being retried", what, readJob())
			}
			time.Sleep(time.Millisecond)
		}
		return handled, err
	}
	budget := readJob().MaxAttempts
	if budget < 2 {
		t.Fatalf("the job's budget is %d; this test needs a budget the outage can outlive", budget)
	}
	for deadline := time.Now().Add(30 * time.Second); readJob().AttemptCount < budget-1; {
		if handled, err := cycle(deadline, "the node failing"); handled && err == nil {
			t.Fatal("the node failing: a cycle succeeded")
		}
	}

	phase.Store(refusing)
	for deadline := time.Now().Add(30 * time.Second); refused.Load() < int64(3*budget); {
		handled, err := cycle(deadline, "Tronscan refusing")
		if err != nil {
			t.Fatalf("a refused Tronscan read failed the cycle: %v", err)
		}
		if !handled {
			continue
		}
		if job := readJob(); job.Status != "pending" || job.AttemptCount != budget-1 {
			t.Fatalf("after %d refused read(s) the job is %+v and the wallet %q: a Tronscan outage spent "+
				"the wallet's history attempts", refused.Load(), job, readWallet().HistorySyncStatus)
		}
	}
	job := readJob()
	if want := "history backfill failed with code history_tron_provider_unavailable: " + tronscanNamed +
		"; Tronscan answered HTTP 429 for /api/block"; job.LastError != want {
		t.Fatalf("the job's last error is %q, want %q: fiatless history must name Tronscan's host", job.LastError, want)
	}
	if strings.Contains(job.LastError, "key-secret") {
		t.Fatalf("the job's last error quotes the key: %q", job.LastError)
	}
	if deposit := readWallet(); deposit.HistorySyncStatus != models.DepositHistorySyncStatusRunning {
		t.Fatalf("wallet during the outage = %q, want running", deposit.HistorySyncStatus)
	}

	phase.Store(answering)
	for deadline := time.Now().Add(10 * time.Second); readWallet().HistorySyncStatus != models.DepositHistorySyncStatusCompleted; {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("Tronscan answers again, yet the cycle failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("Tronscan answers again, yet the wallet is %q and its job %+v", readWallet().HistorySyncStatus, readJob())
		}
		time.Sleep(time.Millisecond)
	}
}
