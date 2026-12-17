package tron

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A Tronscan that answers 404 or 400 is a wrong TRONSCAN_BASE_URL, which no wait mends: each read spends an attempt and
// fails its cycle, so the wallet ends failed for that named cause instead of waiting forever behind a ready /readyz.
func TestATronscanThatDoesNotServeThePathSpendsAttemptsAndEndsNamed(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadRequest} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			networkID, assetID := seedTronNetwork(t, db)
			depositWalletID := seedTronWallet(t, db, networkID, assetID)
			seedTronLiveCheckpoint(t, db, networkID)
			enrollTronWallet(t, db, networkID, depositWalletID)
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"message":"some parameters are invalid or out of range"}`, code)
			}))
			defer index.Close()
			discovery, err := NewTronscanDiscovery(tronscan.NewClient(index.URL, "key-secret", 0, nil), tronscanNamed)
			if err != nil {
				t.Fatal(err)
			}
			loader, err := NewSQLAssetLoader(db)
			if err != nil {
				t.Fatal(err)
			}
			config := historybackfill.DefaultConfig()
			config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
			worker := newTronWorker(t, db, networkID, assetID, discovery, &stubBlocks{}, loader, config)

			var deposit models.DepositWallet
			failedCycles := 0
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
				handled, err := worker.RunOnce(context.Background())
				if handled && err == nil {
					t.Fatal("a read Tronscan refused with 404 or 400 left the cycle clean")
				}
				if err != nil {
					failedCycles++
					if !strings.Contains(err.Error(), "history_tron_tronscan_misconfigured") ||
						strings.Contains(err.Error(), "key-secret") {
						t.Fatalf("cycle error %q, want the misconfiguration named without the key", err)
					}
				}
				if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
					t.Fatal(err)
				}
				if deposit.HistorySyncStatus == models.DepositHistorySyncStatusFailed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("after %d failed cycle(s) the wallet is %q, want failed once its attempts ran out",
						failedCycles, deposit.HistorySyncStatus)
				}
			}
			var job struct {
				Status    string
				LastError string
			}
			if err := db.Raw(`SELECT status, last_error FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
				depositWalletID).Scan(&job).Error; err != nil {
				t.Fatal(err)
			}
			// A walk reads Tronscan's tip first.
			if job.Status != "failed" || !strings.Contains(job.LastError, "history_tron_tronscan_misconfigured") ||
				!strings.Contains(job.LastError, "TRONSCAN_BASE_URL") ||
				!strings.Contains(job.LastError, fmt.Sprintf("HTTP %d for /api/block", code)) ||
				deposit.HistorySyncFailureCode == nil || *deposit.HistorySyncFailureCode != "history_backfill_attempts_exhausted" {
				t.Fatalf("the job ended %+v (wallet code %v), want failed after its attempts with a last_error naming "+
					"the setting, the status and the path", job, deposit.HistorySyncFailureCode)
			}
		})
	}
}

// The status is a structured fact: what the request carried (the base URL's path, query or key) never reaches it.
func TestTronscanStatusIsNamedWithoutTheBaseURL(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer index.Close()
	client := tronscan.NewClient(index.URL+"/path-secret?apikey=query-secret", "key-secret", 0, nil)
	discovery, err := NewTronscanDiscovery(client, tronscanNamed)
	if err != nil {
		t.Fatal(err)
	}
	_, err = discovery.BlocksForAddress(context.Background(), walletAddress, 0, 0, 50)
	safe := &historybackfill.SafeError{}
	if !errors.As(err, &safe) || safe.Code != "history_tron_tronscan_misconfigured" || safe.BackPressure ||
		!safe.Retryable || !strings.HasPrefix(safe.Diagnostic, tronscanNamed+"; Tronscan answered HTTP 404 for /api/transaction") {
		t.Fatalf("got %v (diagnostic %q), want an attempt-spending misconfiguration naming HTTP 404", err, safe.Diagnostic)
	}
	for _, secret := range []string{"key-secret", "path-secret", "query-secret"} {
		if strings.Contains(safe.Diagnostic, secret) {
			t.Fatalf("the diagnostic quotes %s: %q", secret, safe.Diagnostic)
		}
	}
}
