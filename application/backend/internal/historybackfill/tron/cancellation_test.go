package tron

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The transport returns either the cancellation or a body cut short by it, by race; both must reach
// the worker's errors.Is(context.Canceled) check, or every deploy costs an attempt.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		providerErr error
	}{
		{"provider reports the cancellation", context.Canceled},
		{"provider reports a truncated body", errors.New("tronscan account/transaction: malformed response: unexpected end of JSON input")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{err: testCase.providerErr, cancel: cancel}, &stubBlocks{}, nil)
			_, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation to reach the worker's own "+
					"errors.Is(context.Canceled) check unbroken", err)
			}
		})
	}
}

// Restarts during a Tronscan hang, more than the job's whole budget: a shutdown is not the wallet's fault.
func TestRestartsDuringAHungTronscanReadSpendNoAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	enrollTronWallet(t, db, networkID, depositWalletID)

	reading := make(chan struct{}, 1)
	index := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case reading <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer index.Close()
	discovery, err := NewTronscanDiscovery(tronscan.NewClient(index.URL, "", 0, nil), tronscanNamed)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	worker := newTronWorker(t, db, networkID, assetID, discovery, &stubBlocks{}, loader, config)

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
	budget := readJob().MaxAttempts
	if budget < 2 {
		t.Fatalf("the job's budget is %d; restarts must be able to outlive it", budget)
	}
	for restart := 1; restart <= budget+1; restart++ {
		ctx, cancel := context.WithCancel(context.Background())
		finished := make(chan error, 1)
		go func() {
			_, err := worker.RunOnce(ctx)
			finished <- err
		}()
		select {
		case <-reading:
		case err := <-finished:
			cancel()
			t.Fatalf("restart %d: the cycle ended before reading Tronscan (%v); job %+v", restart, err, readJob())
		case <-time.After(30 * time.Second):
			cancel()
			t.Fatalf("restart %d: no Tronscan read began; job %+v", restart, readJob())
		}
		cancel()
		if err := <-finished; !errors.Is(err, context.Canceled) {
			t.Fatalf("restart %d: the cycle returned %v, want the shutdown's cancellation", restart, err)
		}
		job := readJob()
		if job.Status != "pending" || job.AttemptCount != 0 {
			t.Fatalf("after restart %d the job is %+v: a shutdown during a read spent the wallet's history "+
				"attempts, so routine restarts during a Tronscan outage fail it for good", restart, job)
		}
		if !strings.Contains(job.LastError, "history_backfill_cancelled") {
			t.Fatalf("after restart %d the job's last error is %q, want it to name the cancellation", restart, job.LastError)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
