package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/withdrawalreaper"
	api "fiatless/pkg/proto/tron/api"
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

func TestANodeReadFailureReleasesTheClaim(t *testing.T) {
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
				"queued - reference_block_unavailable attempts=1 fence=1 lease=none ready"; got != want {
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
				   AND lease_fencing_token = 2 AND attempt_count = 2
			`, fixture.withdrawalID); got != 1 {
				t.Fatalf("withdrawal after the retry = %q, want it claimed under fence 2",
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

// No parked state exists: each release counts an attempt, and the reaper closes the row once spent.
func TestABurnAddressDestinationIsNotRetriedForever(t *testing.T) {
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
		   AND failure_retryable = FALSE AND completed_at IS NOT NULL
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
