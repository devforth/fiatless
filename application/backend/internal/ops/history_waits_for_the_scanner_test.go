package ops

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One history task cycle as the binary runs it: the enrollment pass, then one delivery. Returns the failed cycles' errors.
func (n admissionNetwork) taskCycles(t *testing.T, cycles int) []string {
	t.Helper()
	var failed []string
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(n.blockchainID, n.family.mode))
		if err != nil {
			t.Fatal(err)
		}
		pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
		if err != nil {
			t.Fatal(err)
		}
		store, err := historybackfill.NewSQLStore(runtime, pageWriter)
		if err != nil {
			t.Fatal(err)
		}
		var adapters []historybackfill.Adapter
		for _, key := range n.family.keys(n.blockchainID) {
			adapters = append(adapters, admissionHistoryAdapter{
				key: key, stream: n.family.stream, db: runtime, loadAssets: n.family.loadAssets, available: true,
			})
		}
		registry, err := historybackfill.NewRegistry(adapters...)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := historybackfill.NewWorker(store, registry,
			historybackfill.Config{WorkerID: "scanner-wait-test"})
		if err != nil {
			t.Fatal(err)
		}
		for range cycles {
			if err := historybackfill.DrainWithEnrollment(context.Background(), runtime, n.enqueuer, worker,
				[]uuid.UUID{n.blockchainID}, historybackfill.DefaultEnrollmentMaxAttempts); err != nil {
				failed = append(failed, err.Error())
			}
		}
	})
	return failed
}

// The scanner's fail() on a step that did not finish; its next good step clears it.
func (n admissionNetwork) scannerStale(t *testing.T, stale bool) {
	t.Helper()
	if stale {
		testutil.MustExec(t, n.db, `UPDATE chain_sync_checkpoints
			   SET scanner_stale = true, last_error = 'read_heads_failed', updated_at = clock_timestamp()
			 WHERE blockchain_id = ?`, n.blockchainID)
		return
	}
	testutil.MustExec(t, n.db, `UPDATE chain_sync_checkpoints
		   SET scanner_stale = false, last_error = NULL, last_successful_scan_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, n.blockchainID)
}

func (n admissionNetwork) newestGeneration(t *testing.T) int64 {
	t.Helper()
	var newest int64
	if err := n.db.Raw(`SELECT COALESCE(MAX(generation), 0) FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		n.depositID).Scan(&newest).Error; err != nil {
		t.Fatal(err)
	}
	return newest
}

// A resumed wallet waits for the enrollment pass; ten cycles of a stale scanner (about ten seconds) used to fail it
// for good. It waits instead, fails no cycle, and is walked once the scanner is back, with no second resume.
func TestAScannerHiccupNeverFailsAResumedWallet(t *testing.T) {
	for _, family := range admissionFamilies {
		t.Run(family.name, func(t *testing.T) {
			n := seedAdmissionNetwork(t, family)
			n.enroll(t)
			n.walk(t, false)
			if state := n.state(t); state.Status != "failed" {
				t.Fatalf("premise: the failing walk left %s, want failed", state)
			}
			testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if _, err := ResumeWalletHistory(context.Background(), runtime, ResumeHistoryRequest{
					DepositWalletID: n.depositID, Operator: "history-operator", Reason: "the node is back",
				}); err != nil {
					t.Fatalf("resume the wallet's history: %v", err)
				}
			})
			n.scannerStale(t, true)
			if failed := n.taskCycles(t, 2*historybackfill.DefaultEnrollmentMaxAttempts); len(failed) != 0 {
				t.Fatalf("a stale scanner failed %d history cycle(s), first %q", len(failed), failed[0])
			}
			if state := n.state(t); state.Status != "pending" {
				t.Fatalf("while the scanner is stale the resumed wallet is %s, want pending", state)
			}
			n.scannerStale(t, false)
			n.taskCycles(t, historybackfill.DefaultEnrollmentMaxAttempts)
			if state := n.state(t); !state.Sweepable || n.newestGeneration(t) != 2 {
				t.Fatalf("once the scanner is back the wallet is %s at generation %d, want completed at generation 2",
					state, n.newestGeneration(t))
			}
		})
	}
}

// After a listing the Tron treasury is walked again; a stale scanner then must not fail its history, which would
// leave the new token's treasury funding uncounted until an operator resumed it.
func TestAScannerHiccupAtATokenListingLeavesTheTreasuryToBeWalkedAgain(t *testing.T) {
	for _, family := range admissionFamilies {
		if family.name != "Tron" {
			continue
		}
		n := seedAdmissionNetwork(t, family)
		n.enroll(t)
		n.walk(t, true)
		treasury := func() (string, string) {
			t.Helper()
			var row struct {
				Status string  `gorm:"column:history_sync_status"`
				Code   *string `gorm:"column:history_sync_failure_code"`
			}
			if err := n.db.Raw(`SELECT history_sync_status, history_sync_failure_code FROM wallet_meta
				WHERE blockchain_id = ?`, n.blockchainID).Scan(&row).Error; err != nil {
				t.Fatal(err)
			}
			if row.Code == nil {
				return row.Status, "-"
			}
			return row.Status, *row.Code
		}
		if status, code := treasury(); status != "completed" {
			t.Fatalf("premise: the treasury's first walk left %s (%s), want completed", status, code)
		}
		revision := n.admit(t)
		n.scannerStale(t, true)
		if failed := n.taskCycles(t, 2*historybackfill.DefaultEnrollmentMaxAttempts); len(failed) != 0 {
			t.Fatalf("a stale scanner failed %d history cycle(s), first %q", len(failed), failed[0])
		}
		if status, code := treasury(); status != "pending" {
			t.Fatalf("while the scanner is stale the treasury is %s (%s), want pending", status, code)
		}
		n.scannerStale(t, false)
		n.taskCycles(t, historybackfill.DefaultEnrollmentMaxAttempts)
		if status, code := treasury(); status != "completed" {
			t.Fatalf("the treasury was not walked again at revision %d once the scanner was back: %s (%s)",
				revision, status, code)
		}
	}
}
