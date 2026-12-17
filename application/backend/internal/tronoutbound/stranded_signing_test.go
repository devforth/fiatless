package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"gorm.io/gorm"
)

// The zero address: the builder refuses it, so a withdrawal to it can never be signed.
const tronBurnAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"

type brokenNode struct {
	fundedTreasury
	block *api.BlockExtention
	err   error
}

func (n brokenNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return n.block, n.err
}

func (n brokenNode) BroadcastRaw(context.Context, []byte) (bool, string, error) {
	return false, "", errors.New("broken node does not broadcast")
}

func (f adoptionFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	return value
}

const withdrawalState = `
	SELECT status || ' ' || COALESCE(lease_owner, '-') || ' ' || COALESCE(last_error, '-')
	    || ' attempts=' || attempt_count || ' fence=' || lease_fencing_token
	    || CASE WHEN lease_acquired_at IS NULL AND lease_expires_at IS NULL
	            THEN ' lease=none' ELSE ' lease=held' END
	    || CASE WHEN next_attempt_at <= clock_timestamp()
	            THEN ' ready' ELSE ' not-ready' END
	  FROM withdrawals WHERE id = ?`

// Back-pressure, not a delivery: the claim is released with its attempt refunded.
func TestANodeReadFailureReleasesTheClaim(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		node brokenNode
	}{
		{"GetNowBlock2 times out", brokenNode{
			err: errors.New("rpc error: code = DeadlineExceeded desc = context deadline exceeded"),
		}},
		{"the block is incomplete", brokenNode{block: &api.BlockExtention{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newAdoptionFixture(t)
			ctx := context.Background()

			if err := fixture.workerWith(t, test.node).ProcessNext(ctx); err == nil {
				t.Fatal("a cycle with no usable reference block reported success")
			}
			if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
				"queued - reference_block_unavailable attempts=0 fence=1 lease=none ready"; got != want {
				t.Fatalf("withdrawal after the failed cycle = %q, want %q", got, want)
			}
			if got := fixture.scalar(t, `
				SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?
			`, fixture.withdrawalID); got != 0 {
				t.Fatalf("signed intents = %d, want none for a cycle that never signed", got)
			}
			if got := fixture.scalar(t, `
				SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ?
			`, fixture.withdrawalID); got != 0 {
				t.Fatalf("reservations = %d, want none for a cycle that never signed", got)
			}

			if err := fixture.workerWith(t, stubNode{}).ProcessNext(ctx); err != nil {
				t.Fatalf("the cycle after the outage: %v", err)
			}
			if got := fixture.scalar(t, `
				SELECT count(*) FROM withdrawals
				 WHERE id = ? AND status = 'signing' AND lease_owner = 'tron-recovery'
				   AND lease_fencing_token = 2 AND attempt_count = 1
			`, fixture.withdrawalID); got != 1 {
				t.Fatalf("withdrawal after the retry = %q, want it claimed under fence 2 on its first attempt",
					fixture.text(t, withdrawalState, fixture.withdrawalID))
			}
			if got := fixture.scalar(t, `
				SELECT count(*) FROM signed_transaction_intents
				 WHERE withdrawal_id = ? AND withdrawal_fencing_token = 2
			`, fixture.withdrawalID); got != 1 {
				t.Fatalf("signed intents under fence 2 = %d, want the retry's one", got)
			}
		})
	}
}

// Past the whole budget and a reaper pass, a timing-out head read spends nothing. As runtime.
func TestAHeadReadThatKeepsTimingOutSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixture(t)
	ctx := context.Background()
	budget := fixture.scalar(t, `SELECT max_attempts FROM withdrawals WHERE id = ?`, fixture.withdrawalID)
	node := brokenNode{err: errors.New("rpc error: code = DeadlineExceeded desc = context deadline exceeded")}
	fixture.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := int64(0); cycle < budget+2; cycle++ {
			if err := worker.ProcessNext(ctx); err == nil || !strings.Contains(err.Error(), "DeadlineExceeded") {
				t.Fatalf("cycle %d = %v, want the head read's timeout", cycle, err)
			}
		}
	})
	var reaped int
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		reaper, err := withdrawalreaper.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if reaped, err = reaper.FailExhausted(ctx, fixture.networks(), 50); err != nil {
			t.Fatal(err)
		}
	})
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID), fmt.Sprintf(
		"queued - reference_block_unavailable attempts=0 fence=%d lease=none ready", budget+2); got != want || reaped != 0 {
		t.Fatalf("after %d timed-out head reads the withdrawal is %q with %d reaped, want %q and none",
			budget+2, got, reaped, want)
	}
}

// As runtime, clause by clause: only a claim sent back to the queue, by one, for a no-send code, unsigned, is refunded.
func TestTheSchemaRefundsOnlyAnUnsignedNoSendRelease(t *testing.T) {
	const (
		release = `
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       attempt_count = attempt_count - ?, last_error = ?, last_error_at = clock_timestamp()
			 WHERE id = ?`
		fail = `
			UPDATE withdrawals
			   SET status = 'failed', next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       failure_code = 'attempts_exhausted', failure_message = 'refund probe',
			       completed_at = clock_timestamp(),
			       attempt_count = attempt_count - ?, last_error = ?, last_error_at = clock_timestamp()
			 WHERE id = ?`
		noSend = "reference_block_unavailable"
	)
	ctx := context.Background()
	claim := func(t *testing.T, f adoptionFixture) Lease {
		t.Helper()
		execution, err := f.store.Claim(ctx, "tron-worker", f.networks(), 2*time.Minute)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return execution.Lease
	}
	spend := func(t *testing.T, f adoptionFixture) {
		t.Helper()
		if err := f.store.ReleaseClaim(ctx, claim(t, f), 0, "signing_failed"); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
	for _, test := range []struct {
		name      string
		setUp     func(t *testing.T, f adoptionFixture)
		statement string
		refund    int
		code      string
		admitted  bool
	}{
		{"a claim released for a no-send code", func(t *testing.T, f adoptionFixture) { claim(t, f) },
			release, 1, noSend, true},
		{"a claim that lost a treasury race", func(t *testing.T, f adoptionFixture) { claim(t, f) },
			release, 1, treasuryHeldBackCode, true},
		{"a code the schema does not name", func(t *testing.T, f adoptionFixture) { claim(t, f) },
			release, 1, "signing_failed", false},
		{"two attempts at once", func(t *testing.T, f adoptionFixture) { spend(t, f); claim(t, f) },
			release, 2, noSend, false},
		{"a claim whose fence signed", func(t *testing.T, f adoptionFixture) {
			if _, err := f.store.PrepareSignedTransaction(ctx, claim(t, f), f.signer, SigningRequest{
				Reference:       ReferenceBlock{Number: 1, ID: make([]byte, 32)},
				ExpirationAfter: time.Minute, MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
			}); err != nil {
				t.Fatalf("sign: %v", err)
			}
		}, release, 1, noSend, false},
		{"a row already back in the queue", spend, release, 1, noSend, false},
		{"a claim that failed instead", func(t *testing.T, f adoptionFixture) { claim(t, f) },
			fail, 1, noSend, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			test.setUp(t, f)
			before := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, f.withdrawalID)
			var err error
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				err = runtime.Exec(test.statement, test.refund, test.code, f.withdrawalID).Error
			})
			if !test.admitted {
				testutil.RequireRefusal(t, err, "23514",
					"withdrawal attempt count may change only on a fenced signing claim", test.name)
				return
			}
			if err != nil {
				t.Fatalf("the refund was refused: %v", err)
			}
			if got := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, f.withdrawalID); got != before-1 {
				t.Fatalf("attempts = %d after the refund, want %d", got, before-1)
			}
		})
	}
}

// No parked state exists: each release counts an attempt, and the reaper closes the row once spent.
func TestABurnAddressDestinationIsNotRetriedForever(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixtureFor(t, tronBurnAddress)
	ctx := context.Background()
	mustExec(t, fixture.db, `UPDATE withdrawals SET max_attempts = 2 WHERE id = ?`,
		fixture.withdrawalID)
	worker := fixture.workerWith(t, stubNode{})

	for attempt := 1; attempt <= 2; attempt++ {
		err := worker.ProcessNext(ctx)
		if !errors.Is(err, ErrSigningFailed) ||
			!strings.Contains(err.Error(), "recipient is the burn address") {
			t.Fatalf("cycle %d = %v, want the builder's refusal surfaced", attempt, err)
		}
		if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
			fmt.Sprintf("queued - signing_failed attempts=%d fence=%d lease=none ready",
				attempt, attempt); got != want {
			t.Fatalf("withdrawal after cycle %d = %q, want %q", attempt, got, want)
		}
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?
	`, fixture.withdrawalID); got != 0 {
		t.Fatalf("signed intents = %d, want none: the builder refused every time", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ?
	`, fixture.withdrawalID); got != 0 {
		t.Fatalf("reservations = %d, want none: nothing was ever signed", got)
	}

	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("an exhausted withdrawal was claimed again: %v", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"queued - signing_failed attempts=2 fence=2 lease=none ready"; got != want {
		t.Fatalf("withdrawal after exhaustion = %q, want %q", got, want)
	}

	reaper, err := withdrawalreaper.NewStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	if reaped, err := reaper.FailExhausted(ctx, fixture.networks(), 10); err != nil || reaped != 1 {
		t.Fatalf("reaped = %d, %v; want exactly this withdrawal", reaped, err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'failed' AND failure_code = ?
		   AND completed_at IS NOT NULL
		   AND lease_owner IS NULL AND next_attempt_at IS NULL
	`, fixture.withdrawalID, withdrawalreaper.FailureCode); got != 1 {
		t.Fatalf("withdrawal after the reaper = %q, want failed as attempts_exhausted",
			fixture.text(t, withdrawalState, fixture.withdrawalID))
	}
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("a failed withdrawal was claimed: %v", err)
	}
}

// A lost acknowledgement after a committed signing must not release; only this claim's fence counts.
func TestAReleaseAfterACommittedSigningIsRefused(t *testing.T) {
	fixture := newAdoptionFixture(t)
	ctx := context.Background()
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}

	execution, err := fixture.store.Claim(ctx, "tron-worker", fixture.networks(), 2*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		ctx, execution.Lease, fixture.signer, SigningRequest{
			Reference:       ReferenceBlock{Number: 1, ID: reference},
			ExpirationAfter: 2 * time.Second,
			MaximumFeeSun:   big.NewInt(1_100_000),
			ProviderID:      "tron-node",
		})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	if err := fixture.store.ReleaseClaim(
		ctx, execution.Lease, 0, "signing_failed"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("release with this claim's intent committed = %v, want ErrStillLive", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"signing tron-worker - attempts=1 fence=1 lease=held not-ready"; got != want {
		t.Fatalf("withdrawal after the refused release = %q, want %q untouched", got, want)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("active holds = %d, want both still held for a live transaction", got)
	}

	fixture.waitForExpiry(t, prepared.Expiration)
	if err := fixture.worker(t).RecoverExpired(ctx); err != nil {
		t.Fatalf("recover the expired episode: %v", err)
	}
	retry, err := fixture.store.Claim(ctx, "tron-worker", fixture.networks(), 2*time.Minute)
	if err != nil {
		t.Fatalf("claim the retry: %v", err)
	}
	if err := fixture.store.ReleaseClaim(
		ctx, retry.Lease, 0, "reference_block_unavailable"); err != nil {
		t.Fatalf("release of the retry = %v; an earlier episode's intent must not strand it", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"queued - reference_block_unavailable attempts=2 fence=2 lease=none ready"; got != want {
		t.Fatalf("withdrawal after the retry's release = %q, want %q", got, want)
	}
}
