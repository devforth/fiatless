package outbound

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// A worker whose claim lapsed and was taken again ends nothing: every door but the claim's own finds no row to move.
// Nor does a claim's own door once it signed.
func TestAClaimIsEndedOnlyUnderItsOwnFence(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	ctx := context.Background()
	id := f.payout(t, f.native, "2")
	lease := f.claim(t, false)
	stale := lease
	stale.FencingToken--
	state := func() string {
		t.Helper()
		return f.text(t, `
			SELECT withdrawal.status || '/' || withdrawal.attempt_count || '/' || COALESCE(withdrawal.lease_owner, '-')
			    || '/' || COALESCE((SELECT string_agg(status, ',') FROM outbound_broadcast_attempts
			                         WHERE withdrawal_id = withdrawal.id), '-')
			  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, id)
	}
	refused := func(door, want string, err error) {
		t.Helper()
		if !errors.Is(err, ErrStateConflict) {
			t.Fatalf("%s not of this claim = %v, want ErrStateConflict", door, err)
		}
		if got := state(); got != want {
			t.Fatalf("%s not of this claim left the payout %s, want %s", door, got, want)
		}
	}
	claimed := "signing/1/kinds-lane/-"
	refused("a release", claimed, f.store.ReleaseClaim(ctx, stale, 0, "signing_failed"))
	refused("an unsigned release", claimed, f.store.ReleaseUnsignedClaim(ctx, stale, 0, "signing_failed"))
	refused("a deferral", claimed, f.store.DeferUnsignedClaim(ctx, stale, 0, SigningInterruptedCode))
	refused("a failure", claimed, f.store.FailUnsignedClaim(ctx, stale, "signing_failed", "it could not be signed"))

	prepared, err := f.prepareOn(t, f.store, lease, f.signedFor(t, lease, "0.5"))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for door, err := range map[string]error{
		"release": f.store.ReleaseUnsignedClaim(ctx, lease, 0, "signing_failed"),
		"defer":   f.store.DeferUnsignedClaim(ctx, lease, 0, SigningInterruptedCode),
		"fail":    f.store.FailUnsignedClaim(ctx, lease, "signing_failed", "it could not be signed"),
	} {
		if !errors.Is(err, ErrClaimSigned) || state() != "signing/1/kinds-lane/started" {
			t.Fatalf("%s of a claim that signed = %v and the payout %s, want ErrClaimSigned and it kept", door, err, state())
		}
	}
	send := func(door string, prepared Prepared) {
		t.Helper()
		for outcome, sendErr := range map[SendOutcome]error{SendAccepted: nil, SendRejected: errors.New("refused")} {
			_, err := f.store.Broadcast(ctx, prepared, RequeueRejectedParkAmbiguous, 0,
				func(context.Context, []byte) (SendOutcome, string, error) { return outcome, "kinds-node", sendErr })
			refused(door+" "+string(outcome), "signing/1/kinds-lane/started", err)
		}
	}
	passed, another := prepared, prepared
	passed.WithdrawalFencingToken--
	another.BroadcastAttemptToken = uuid.New()
	send("a send", passed)
	send("another worker's send", another)
}

// A cycle cut at its signing's commit waits for that commit and sees it: whichever door ends the claim, the payout is
// left to its lane's proof.
func TestAClaimEndedAtItsOwnSigningsCommitIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, door := range map[string]func(*Store, Lease) error{
		"defer":   func(s *Store, lease Lease) error { return s.DeferUnsignedClaim(ctx, lease, 0, SigningInterruptedCode) },
		"release": func(s *Store, lease Lease) error { return s.ReleaseUnsignedClaim(ctx, lease, 0, "signing_failed") },
		"fail": func(s *Store, lease Lease) error {
			return s.FailUnsignedClaim(ctx, lease, "signing_failed", "it failed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKindsFixture(t)
			id := f.payout(t, f.native, "2")
			lease := f.claim(t, false)
			signing := f.db.Begin()
			defer signing.Rollback()
			store, err := NewStore(signing, f.store.lane)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.prepareOn(t, store, lease, f.signedFor(t, lease, "0.5")); err != nil {
				t.Fatalf("prepare: %v", err)
			}
			ended := make(chan error, 1)
			go func() { ended <- door(f.store, lease) }()
			testutil.WaitForLockWait(t, f.db, "withdrawals")
			if err := signing.Commit().Error; err != nil {
				t.Fatal(err)
			}
			if err := <-ended; !errors.Is(err, ErrClaimSigned) {
				t.Fatalf("%s over its own signing = %v, want ErrClaimSigned", name, err)
			}
			if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, id); got != "signing/1" {
				t.Fatalf("the payout is %s, want signing for its lane's proof", got)
			}
		})
	}
}
