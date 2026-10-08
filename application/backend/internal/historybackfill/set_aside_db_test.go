package historybackfill_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const injectedHistoryRefusal = "the database refuses this history job"

// When a refusal lands: at COMMIT, as the job's own asset-snapshot check does, or in the write itself.
const (
	atCommit   = "DEFERRABLE INITIALLY DEFERRED"
	inTheWrite = "NOT DEFERRABLE"
)

// Refuses, at timing, every update of table's row id that matches when.
func refuseHistoryWrite(t *testing.T, db *gorm.DB, timing, table string, id uuid.UUID, when string) (repair func()) {
	t.Helper()
	testutil.MustExec(t, db, `CREATE OR REPLACE FUNCTION test_refuse_history_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION '`+injectedHistoryRefusal+`' USING ERRCODE = '23514'; END $$`)
	testutil.MustExec(t, db, `CREATE CONSTRAINT TRIGGER test_refuse_history_write AFTER UPDATE ON `+table+`
		`+timing+` FOR EACH ROW WHEN (NEW.id = '`+id.String()+`'::uuid AND `+when+`)
		EXECUTE FUNCTION test_refuse_history_write()`)
	return func() { testutil.MustExec(t, db, `DROP TRIGGER test_refuse_history_write ON `+table) }
}

func historyStore(t *testing.T, db *gorm.DB) *historybackfill.SQLStore {
	t.Helper()
	store, err := historybackfill.NewSQLStore(db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	return store
}

// Long enough to outlast a claim and its write under load; the schema fences a shrinking lease, so it is waited out.
const setAsideLease = 2 * time.Second

func waitOutLease(t *testing.T, db *gorm.DB, jobID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, db, `SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0)::double precision)
		FROM history_backfill_jobs WHERE id = ?`, jobID)
}

func jobOf(t *testing.T, db *gorm.DB, walletID uuid.UUID) uuid.UUID {
	t.Helper()
	var jobID uuid.UUID
	if err := db.Raw(`SELECT id FROM history_backfill_jobs WHERE deposit_wallet_id = ?`, walletID).
		Row().Scan(&jobID); err != nil {
		t.Fatalf("find the history job of %s: %v", walletID, err)
	}
	return jobID
}

// The job's claim rolled back, so the job was first in line again on every claim: the wallet refused to be marked
// running, or the database refused the claim's own write. Now the job waits for an operator after
// quarantine.Threshold claims and the other nine complete.
func TestAHistoryJobWhoseClaimKeepsFailingIsSetAsideAndTheOthersComplete(t *testing.T) {
	for _, tc := range []struct {
		name string
		// Breaks every claim of the poison wallet's job; returns the repair.
		refuse func(t *testing.T, db *gorm.DB, wallet, job uuid.UUID) func()
	}{
		{"the wallet refuses to run", func(t *testing.T, db *gorm.DB, wallet, _ uuid.UUID) func() {
			return refuseHistoryWrite(t, db, atCommit, "deposit_wallets", wallet, "NEW.history_sync_status = 'running'")
		}},
		{"the database refuses the claim", func(t *testing.T, db *gorm.DB, _, job uuid.UUID) func() {
			return refuseHistoryWrite(t, db, inTheWrite, "history_backfill_jobs", job, "NEW.status = 'running'")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { claimKeepsFailing(t, tc.refuse) })
	}
}

func claimKeepsFailing(t *testing.T, refuse func(t *testing.T, db *gorm.DB, wallet, job uuid.UUID) func()) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	wallets := make([]uuid.UUID, 10)
	for index := range wallets {
		wallets[index] = fixture.seedWallet(t, fmt.Sprintf("wallet-%d", index), base.Add(time.Duration(index)*time.Second), 1)
	}
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, len(wallets)); err != nil {
		t.Fatalf("enroll the ten wallets: %v", err)
	}
	poison := wallets[4]
	poisonJob := jobOf(t, fixture.db, poison)
	repair := refuse(t, fixture.db, poison, poisonJob)
	native, _ := evmStreamKeys(fixture.blockchainID)
	keys := []historybackfill.AdapterKey{native}
	want := fmt.Sprintf("operator_attention/%d/history_claim_refused SQLSTATE 23514", quarantine.Threshold)

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := historyStore(t, runtime)
		refused, completed := 0, 0
		for claim := 0; claim < 20; claim++ {
			job, err := store.Claim(ctx, "history-1", keys, time.Minute)
			if errors.Is(err, historybackfill.ErrNoJob) {
				break
			}
			if err != nil && strings.Contains(err.Error(), injectedHistoryRefusal) {
				refused++
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", claim, err)
			}
			if err := store.Complete(ctx, *job); err != nil {
				t.Fatalf("complete %s: %v", job.ID, err)
			}
			completed++
		}
		if refused != quarantine.Threshold || completed != 9 {
			t.Fatalf("%d claims refused and %d jobs completed, want %d and the other nine",
				refused, completed, quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if _, err := historyStore(t, runtime).Claim(ctx, "history-2", keys, time.Minute); !errors.Is(err,
			historybackfill.ErrNoJob) {
			t.Fatalf("after a restart the claim = %v, want the set-aside job passed by", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.History, poisonJob); got != want {
		t.Fatalf("the poison job is %s, want %s", got, want)
	}
	var completedWallets int64
	if err := fixture.db.Raw(`SELECT count(*) FROM deposit_wallets WHERE id IN ? AND history_sync_status = 'completed'`,
		wallets).Scan(&completedWallets).Error; err != nil || completedWallets != 9 {
		t.Fatalf("%d wallets completed (%v), want the other nine", completedWallets, err)
	}

	testutil.ReturnSetAside(t, fixture.db, poisonJob)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := historyStore(t, runtime)
		if _, err := store.Claim(ctx, "history-3", keys, time.Minute); err == nil ||
			!strings.Contains(err.Error(), injectedHistoryRefusal) {
			t.Fatalf("the returned job's claim = %v, want it claimed and refused again", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.History, poisonJob); got !=
			"counting/1/history_claim_refused SQLSTATE 23514" {
			t.Fatalf("after the door the poison job is %s, want a new run", got)
		}
		repair()
		job, err := store.Claim(ctx, "history-3", keys, time.Minute)
		if err != nil || job.ID != poisonJob {
			t.Fatalf("claim the repaired job = %v, %v", job, err)
		}
		if err := store.Complete(ctx, *job); err != nil {
			t.Fatalf("complete the repaired job: %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.History, poisonJob); got != "none" {
		t.Fatalf("the completed job still carries %s", got)
	}
}

// Each write that ends a claimed job rolls back on its own, so the job came round again after every lease.
func TestAHistoryJobWhoseOutcomeKeepsFailingIsSetAside(t *testing.T) {
	for _, tc := range []struct {
		name, refusedStatus, code string
		end                       func(context.Context, *historybackfill.SQLStore, historybackfill.Job) error
	}{
		{"completion", "completed", "history_completion_refused",
			func(ctx context.Context, store *historybackfill.SQLStore, job historybackfill.Job) error {
				return store.Complete(ctx, job)
			}},
		{"yield", "pending", "history_yield_refused",
			func(ctx context.Context, store *historybackfill.SQLStore, job historybackfill.Job) error {
				return store.Yield(ctx, job)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newEnrollmentFixture(t)
			ctx := context.Background()
			wallet := fixture.seedWallet(t, "poison", time.Now().UTC().Add(-time.Hour), 1)
			if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
				ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
				t.Fatalf("enroll the wallet: %v", err)
			}
			jobID := jobOf(t, fixture.db, wallet)
			refuseHistoryWrite(t, fixture.db, atCommit, "history_backfill_jobs", jobID,
				"NEW.status = '"+tc.refusedStatus+"'")
			native, _ := evmStreamKeys(fixture.blockchainID)
			keys := []historybackfill.AdapterKey{native}
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store := historyStore(t, runtime)
				for round := 1; round <= quarantine.Threshold; round++ {
					job, err := store.Claim(ctx, "history", keys, setAsideLease)
					if err != nil {
						t.Fatalf("round %d claim: %v", round, err)
					}
					if err := tc.end(ctx, store, *job); err == nil || !strings.Contains(err.Error(), injectedHistoryRefusal) {
						t.Fatalf("round %d %s = %v, want refused", round, tc.name, err)
					}
					waitOutLease(t, fixture.db, jobID)
				}
				if _, err := store.Claim(ctx, "history", keys, setAsideLease); !errors.Is(err, historybackfill.ErrNoJob) {
					t.Fatalf("the claim after the job was set aside = %v, want nothing", err)
				}
			})
			want := fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, tc.code)
			if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got != want {
				t.Fatalf("the job is %s, want %s", got, want)
			}
		})
	}
}

// Finalization runs before every claim, so one exhausted job it could not finalize stopped the whole history lane.
func TestAnExhaustedHistoryJobWhoseFinalizationKeepsFailingIsSetAside(t *testing.T) {
	for _, timing := range []string{atCommit, inTheWrite} {
		t.Run(timing, func(t *testing.T) {
			fixture := newEnrollmentFixture(t)
			ctx := context.Background()
			exhausted := fixture.seedWallet(t, "exhausted", time.Now().UTC().Add(-time.Hour), 1)
			healthy := fixture.seedWallet(t, "healthy", time.Now().UTC().Add(-time.Minute), 1)
			if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
				ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
				t.Fatalf("enroll the wallets: %v", err)
			}
			jobID := jobOf(t, fixture.db, exhausted)
			testutil.WithTriggersDisabled(t, fixture.db, "history_backfill_jobs", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE history_backfill_jobs SET attempt_count = max_attempts WHERE id = ?`, jobID)
			})
			refuseHistoryWrite(t, fixture.db, timing, "history_backfill_jobs", jobID, "NEW.status = 'dead'")
			native, _ := evmStreamKeys(fixture.blockchainID)
			keys := []historybackfill.AdapterKey{native}
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store := historyStore(t, runtime)
				for round := 1; round <= quarantine.Threshold; round++ {
					if _, err := store.FinalizeExhausted(ctx, keys); err == nil ||
						!strings.Contains(err.Error(), injectedHistoryRefusal) {
						t.Fatalf("round %d finalization = %v, want refused", round, err)
					}
				}
				if finalized, err := store.FinalizeExhausted(ctx, keys); finalized || err != nil {
					t.Fatalf("finalization after the job was set aside = %t, %v; want nothing to finalize", finalized, err)
				}
				job, err := store.Claim(ctx, "history", keys, time.Minute)
				if err != nil || job.DepositWalletID != healthy {
					t.Fatalf("the lane's next claim = %+v, %v; want the healthy wallet's job", job, err)
				}
			})
			want := fmt.Sprintf("operator_attention/%d/history_finalization_refused SQLSTATE 23514", quarantine.Threshold)
			if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got != want {
				t.Fatalf("the exhausted job is %s, want %s", got, want)
			}
		})
	}
}

// Only refusals in a row count: a yield that commits ends the run, and a lost lease is never the job's fault.
func TestASuccessEndsAHistoryJobsRunAndALostLeaseNeverCounts(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	wallet := fixture.seedWallet(t, "flaky", time.Now().UTC().Add(-time.Hour), 1)
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	jobID := jobOf(t, fixture.db, wallet)
	repair := refuseHistoryWrite(t, fixture.db, atCommit, "history_backfill_jobs", jobID, "NEW.status = 'pending'")
	native, _ := evmStreamKeys(fixture.blockchainID)
	keys := []historybackfill.AdapterKey{native}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := historyStore(t, runtime)
		for round := 1; round < quarantine.Threshold; round++ {
			job, err := store.Claim(ctx, "history", keys, setAsideLease)
			if err != nil {
				t.Fatalf("round %d claim: %v", round, err)
			}
			if err := store.Yield(ctx, *job); err == nil || !strings.Contains(err.Error(), injectedHistoryRefusal) {
				t.Fatalf("round %d yield = %v, want refused", round, err)
			}
			waitOutLease(t, fixture.db, jobID)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got !=
			fmt.Sprintf("counting/%d/history_yield_refused SQLSTATE 23514", quarantine.Threshold-1) {
			t.Fatalf("after %d refusals the job is %s, want still counting", quarantine.Threshold-1, got)
		}
		repair()
		job, err := store.Claim(ctx, "history", keys, time.Minute)
		if err != nil {
			t.Fatalf("claim the repaired job: %v", err)
		}
		if err := store.Yield(ctx, *job); err != nil {
			t.Fatalf("yield the repaired job: %v", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got != "none" {
			t.Fatalf("after a yield the job carries %s, want its run ended", got)
		}

		job, err = store.Claim(ctx, "history", keys, setAsideLease)
		if err != nil {
			t.Fatalf("claim again: %v", err)
		}
		waitOutLease(t, fixture.db, jobID)
		if err := store.Yield(ctx, *job); !errors.Is(err, historybackfill.ErrLeaseLost) {
			t.Fatalf("a yield past its lease = %v, want the lease lost", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got != "none" {
		t.Fatalf("a lost lease left %s, want nothing counted", got)
	}
}

// A serialization failure is the database's, never the job's: it never counts toward setting one aside.
func TestATransientFailureNeverCountsTowardSettingAHistoryJobAside(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	wallet := fixture.seedWallet(t, "busy", time.Now().UTC().Add(-time.Hour), 1)
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	jobID := jobOf(t, fixture.db, wallet)
	native, _ := evmStreamKeys(fixture.blockchainID)
	lift := testutil.FailSetAsideClears(t, fixture.db)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := historyStore(t, runtime)
		job, err := store.Claim(ctx, "history", []historybackfill.AdapterKey{native}, time.Minute)
		if err != nil {
			t.Fatalf("claim the job: %v", err)
		}
		for round := 0; round <= quarantine.Threshold; round++ {
			var refusal *pgconn.PgError
			if err := store.Complete(ctx, *job); !errors.As(err, &refusal) || refusal.Code != "40001" {
				t.Fatalf("completion %d = %v, want the serialization failure", round, err)
			}
		}
		lift()
		if err := store.Complete(ctx, *job); err != nil {
			t.Fatalf("complete once the database answers: %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.History, jobID); got != "none" {
		t.Fatalf("serialization failures left %s", got)
	}
}
