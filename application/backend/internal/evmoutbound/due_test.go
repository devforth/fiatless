package evmoutbound

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What is not due for a claim: a wait not over yet, and no attempt left.
var notDue = map[string]string{
	"waiting": `next_attempt_at = clock_timestamp() + interval '1 hour'`,
	"spent":   `attempt_count = max_attempts, last_attempt_at = clock_timestamp()`,
}

func becomes(t *testing.T, db *gorm.DB, set string, ids ...uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET `+set+` WHERE id IN ?`, ids)
	})
}

// The reads before and after the claim ask what the claim asks: a waiting or spent sweep's source is not read, and no
// tick waits out a scanner for a payout the claim would leave.
func TestOnlyADueWithdrawalIsReadForOrWaitedFor(t *testing.T) {
	t.Parallel()
	for name, set := range notDue {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			sweep := f.sweep(t, f.db, f.source(t, 5), f.nativeAssetID, "1", "1000000000000000", nil)
			payout := queuedMove(t, f.db, f.nativeAssetID, "payout", "1")
			testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET scanner_stale = true, scanner_lag = NULL
				WHERE blockchain_id = ?`, f.blockchainID)
			networks := []uuid.UUID{f.blockchainID}
			read := func() (sweeps int, waits bool) {
				t.Helper()
				due, err := f.store.dueSweeps(t.Context(), networks, testReorgDepth)
				if err != nil {
					t.Fatal(err)
				}
				_, waits = f.store.dueBehindTheScanner(t.Context(), networks)
				return len(due), waits
			}
			if sweeps, waits := read(); sweeps != 1 || !waits {
				t.Fatalf("both due: %d sweeps read and a scanner wait %v, want 1 and true", sweeps, waits)
			}
			becomes(t, f.db, set, sweep, payout)
			if sweeps, waits := read(); sweeps != 0 || waits {
				t.Fatalf("both %s: %d sweeps read and a scanner wait %v, want none", name, sweeps, waits)
			}
		})
	}
}

// A payout an outflow already paid is named as held only while it is due.
func TestARepeatedPayoutThatIsNotDueIsNotNamed(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	seedOutflowIncident(t, fixture, storeDestination, "1.25", "1250000")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	named := func() bool {
		logs.Reset()
		fixture.store.namePayoutSendHold(t.Context())
		return strings.Contains(logs.String(), outbound.RepeatHoldWaiting)
	}
	if !named() {
		t.Fatal("the due repeated payout is not named")
	}
	for name, set := range notDue {
		if becomes(t, fixture.db, set, fixture.withdrawalIDs[0]); named() {
			t.Fatalf("the %s repeated payout is named as held", name)
		}
		becomes(t, fixture.db, `next_attempt_at = clock_timestamp(), attempt_count = 0, last_attempt_at = NULL`,
			fixture.withdrawalIDs[0])
	}
}
