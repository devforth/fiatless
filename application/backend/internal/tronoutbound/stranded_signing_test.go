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

// tronBurnAddress is the zero address. The builder refuses it as a recipient,
// so a withdrawal to it can never be signed — not now, not on any retry.
const tronBurnAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"

// brokenNode answers the reference-block read the way a real outage does: a
// gRPC error, or a block the worker cannot bind a signature to.
type brokenNode struct {
	block *api.BlockExtention
	err   error
}

func (n brokenNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return n.block, n.err
}

func (n brokenNode) BroadcastRaw(context.Context, []byte) (bool, string, error) {
	return false, "", errors.New("broken node does not broadcast")
}

// text reads one row's state as a single string so a failure names what the
// row actually says instead of "count was 0".
func (f adoptionFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	return value
}

// withdrawalState is everything a claim leaves behind, in one line.
const withdrawalState = `
	SELECT status || ' ' || COALESCE(lease_owner, '-') || ' ' || COALESCE(last_error, '-')
	    || ' attempts=' || attempt_count || ' fence=' || lease_fencing_token
	    || CASE WHEN lease_acquired_at IS NULL AND lease_expires_at IS NULL
	            THEN ' lease=none' ELSE ' lease=held' END
	    || CASE WHEN next_attempt_at <= clock_timestamp()
	            THEN ' ready' ELSE ' not-ready' END
	  FROM withdrawals WHERE id = ?`

// TestANodeReadFailureReleasesTheClaim is the strand this lane shipped with.
//
// Claim moved the row to `signing` and took the lease; a failed NowBlock (one
// gRPC timeout on GetNowBlock2) or an unusable block returned without giving
// either back. Nothing could then move the row: Claim matches only `queued`,
// both recovery queries join tron_transaction_intents and no intent had been
// written, the reaper touches only `queued`, and migration 8 refuses to let
// another worker take over a `signing` lease. Status `signing`, lease expired,
// invisible, forever.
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
			// Back where Claim can see it, saying why, with nothing durable
			// left behind: no transaction was signed, so no hold is owed.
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

			// The node comes back; the next cycle claims and signs it.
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

// TestABurnAddressDestinationIsNotRetriedForever is the other way a claim
// fails before anything is signed: the builder refuses the request itself.
//
// The destination is permanently invalid, so the row must not stay in
// `signing` (stranded) and must not be retried without bound either. The
// schema offers no parked state — withdrawals are queued, signing, broadcast,
// confirming, confirmed, failed or cancelled — so this lane does what every
// sibling does: release the claim, which counts the attempt, and let the
// generic reaper close the row as `failed` once max_attempts is spent.
func TestABurnAddressDestinationIsNotRetriedForever(t *testing.T) {
	fixture := newAdoptionFixtureFor(t, tronBurnAddress)
	ctx := context.Background()
	// Two attempts show the bound; the default is ten.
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

	// Attempts spent: Claim no longer sees it, and the row is untouched.
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("an exhausted withdrawal was claimed again: %v", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"queued - signing_failed attempts=2 fence=2 lease=none ready"; got != want {
		t.Fatalf("withdrawal after exhaustion = %q, want %q", got, want)
	}

	// The reaper closes it, terminally, saying why.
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

// TestAReleaseAfterACommittedSigningIsRefused pins the one case the release
// must not touch. PrepareSignedTransaction commits the intent, both holds and
// the started attempt together; if only its acknowledgement was lost, the
// worker sees an error while a transaction may be includable and money is held
// against it. The release must refuse and leave the row in `signing`, where
// the recovery loop's expiry proof — the owner of those holds — can find it
// (TestACrashBeforeBroadcastDoesNotStrandTheWithdrawal is that ending).
//
// And the refusal keys on THIS claim's fence: an earlier, already-resolved
// intent is not a reason to strand the retry.
func TestAReleaseAfterACommittedSigningIsRefused(t *testing.T) {
	fixture := newAdoptionFixture(t)
	ctx := context.Background()
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}

	// A lease short enough to lapse inside the test, as the crash test does.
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

	// The commit landed; the worker only saw an error. Releasing now would be
	// the double-send this lane exists to prevent.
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

	// Recovery resolves that episode once its window closes.
	fixture.waitForExpiry(t, prepared.Expiration)
	if err := fixture.worker(t).RecoverExpired(ctx); err != nil {
		t.Fatalf("recover the expired episode: %v", err)
	}
	// The retry hits an outage. Its release must not be blocked by the earlier
	// episode's intent, which is resolved and not this claim's.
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
