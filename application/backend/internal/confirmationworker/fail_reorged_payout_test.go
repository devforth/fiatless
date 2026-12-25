package confirmationworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The door, as the role the CLI runs as.
func failReorgedAsRuntime(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) (ops.FailedReorgedPayout, error) {
	t.Helper()
	var (
		failed ops.FailedReorgedPayout
		err    error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = ops.FailReorgedPayout(t.Context(), runtime, ops.FailReorgedPayoutRequest{
			WithdrawalID: withdrawalID, Operator: "owner@example.test", Reason: "checked on an explorer",
		})
	})
	return failed, err
}

// The door's audit rows, and the failure its merchant is told last.
func reorgedFailureTold(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var told string
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM audit_events WHERE action = 'withdrawal.failed_after_reorg'
		           AND target_id = ? AND actor_id = 'owner@example.test') || ' ' ||
		       COALESCE((SELECT payload->>'status' || '/' || (payload->'failure'->>'code') FROM outbox_events
		                  WHERE aggregate_id = ? AND event_type = 'payout.failed'
		                  ORDER BY created_at DESC LIMIT 1), '-')`,
		withdrawalID.String(), withdrawalID.String()).Scan(&told).Error; err != nil {
		t.Fatal(err)
	}
	return told
}

// A confirmed Tron payout a reorg took and whose window then closed can land no more. The door refuses it while its
// bytes may still land, then fails it once: its amount and fee are back in the ledger and its merchant is told.
func TestTheDoorFailsAReorgedTronPayoutOnlyOnceItsBytesAreDead(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	ctx := context.Background()
	execution, err := f.store.Claim(ctx, "tron-worker", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, tronSigningRequest(2*time.Second))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.txHash = prepared.TxHash
	landed := f.payoutAt(t, 42, 420_000, true)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, landed)
	f.confirmAt(t, 42)
	if err := f.store.SettleNext(ctx, "tron-settler"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if _, err := failReorgedAsRuntime(t, f.db, f.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutStands) {
		t.Fatalf("the door on a payout that stands = %v, want ErrReorgedPayoutStands", err)
	}
	f.rewind(t, landed.Block)

	// The bytes may still land: the door and the schema refuse, and nothing moves.
	if _, err := failReorgedAsRuntime(t, f.db, f.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
		t.Fatalf("the door before the proof = %v, want ErrReorgedPayoutMayLand", err)
	}
	testutil.RequireRefusal(t, f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable",
		"fail a confirmed payout whose bytes may still land")
	assertPayoutStands(t, f.db, f.withdrawalID, true)
	countWaits := func() (waits bool) {
		t.Helper()
		if err := f.db.Raw(`SELECT `+outbound.PayoutOffChain("?", "?"), f.blockchainID, f.assetID).
			Row().Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	}
	if !countWaits() {
		t.Fatal("a Count may run while the payout's bytes may still land")
	}

	defer waitForTronExpiration(t, f.db, f.blockchainID, prepared.Expiration)()
	failed, err := failReorgedAsRuntime(t, f.db, f.withdrawalID)
	if err != nil || failed.Landed || failed.WithdrawalID != f.withdrawalID || failed.TxHash != prepared.TxHash {
		t.Fatalf("the door = %+v, %v; want the payout failed as one that can land no more", failed, err)
	}
	if got := payoutState(t, f.db, f.withdrawalID); got !=
		"failed/failed_by_operator off_chain=true confirmed=1 failed=1 incidents=-" {
		t.Fatalf("after the door the payout is %q", got)
	}
	if countWaits() {
		t.Fatal("a Count still waits for a failed payout whose bytes are dead")
	}
	if got := settledByRole(t, f.db, f.withdrawalID); got != "network_fee=0 principal=0" {
		t.Fatalf("after the door the settlement charges %q, want nothing", got)
	}
	if got := reorgedFailureTold(t, f.db, f.withdrawalID); got != "1 failed/failed_by_operator" {
		t.Fatalf("the door told %q, want one audit row and payout.failed", got)
	}
	if _, err := failReorgedAsRuntime(t, f.db, f.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutStands) {
		t.Fatalf("the door a second time = %v, want ErrReorgedPayoutStands", err)
	}
}

// A confirmed payout whose bytes landed again as a failure: the door gives its amount back and leaves the fee the chain
// kept, on the settlement or, where the second landing charged another, on that landing's effects.
func TestTheDoorFailsAPayoutThatLandedAgainAsAFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, charged string }{{"at the same fee", "0.42"}, {"at another fee", "0.765"}} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, 420_000, true)
			seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
			f.rewind(t, first.Block)
			feeSun := int64(420_000)
			if test.charged != "0.42" {
				feeSun = 765_000
			}
			second := f.payoutAt(t, 70, feeSun, false)
			writeAsScanner(t, f.db, f.blockchainID, second)
			if _, err := failReorgedAsRuntime(t, f.db, f.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutStands) {
				t.Fatalf("the door before the landing confirms = %v, want ErrReorgedPayoutStands", err)
			}
			f.confirmAt(t, 70)
			testutil.RequireRefusal(t, f.db.Exec(`
				UPDATE withdrawals
				   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
				       completed_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable",
				"fail the payout and keep its amount charged")

			failed, err := failReorgedAsRuntime(t, f.db, f.withdrawalID)
			if err != nil || !failed.Landed {
				t.Fatalf("the door = %+v, %v; want the payout failed as one that landed", failed, err)
			}
			if got := payoutState(t, f.db, f.withdrawalID); got != "failed/failed_by_operator off_chain=false "+
				"confirmed=1 failed=1 incidents=confirmed_payout_failed:2.5" {
				t.Fatalf("after the door the payout is %q", got)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("after the door the payout charges %s, want the fee alone, %s", charged, test.charged)
			}
			if got := reorgedFailureTold(t, f.db, f.withdrawalID); got != "1 failed/failed_by_operator" {
				t.Fatalf("the door told %q, want one audit row and payout.failed", got)
			}
			if _, err := failReorgedAsRuntime(t, f.db, f.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutStands) {
				t.Fatalf("the door a second time = %v, want ErrReorgedPayoutStands", err)
			}
			// A reorg takes the failed landing too: the settled fee stands, the amount given back does not return.
			f.rewind(t, second.Block)
			if got := settledByRole(t, f.db, f.withdrawalID); got != "network_fee=0.42 principal=0" {
				t.Fatalf("off chain again the failed payout's settlement charges %q, want its fee alone", got)
			}
		})
	}
}

// Every other payout is refused: one the chain failed, one that has no proof its bytes are dead, and no payout at all.
func TestTheDoorRefusesAPayoutItHasNoGroundToFail(t *testing.T) {
	t.Parallel()
	xrpl := settleXRPLLane(t, false, true)
	projectCanonicalOrphan(t, xrpl.db, xrpl.transactionID, "reorg-projector")
	if _, err := failReorgedAsRuntime(t, xrpl.db, xrpl.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
		t.Fatalf("the door on an XRPL payout off chain = %v, want ErrReorgedPayoutMayLand", err)
	}
	if _, err := failReorgedAsRuntime(t, xrpl.db, uuid.New()); !errors.Is(err, ops.ErrReorgedPayoutNotFound) {
		t.Fatalf("the door on no payout = %v, want ErrReorgedPayoutNotFound", err)
	}
	failed := settleXRPLLane(t, false, false)
	projectCanonicalOrphan(t, failed.db, failed.transactionID, "reorg-projector")
	if _, err := failReorgedAsRuntime(t, failed.db, failed.withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutStands) {
		t.Fatalf("the door on a failed payout = %v, want ErrReorgedPayoutStands", err)
	}
	if _, err := ops.FailReorgedPayout(t.Context(), failed.db, ops.FailReorgedPayoutRequest{
		WithdrawalID: failed.withdrawalID, Operator: "owner@example.test", Reason: strings.Repeat("x", 201),
	}); !errors.Is(err, ops.ErrInvalidReorgedPayout) {
		t.Fatalf("the door with an overlong reason = %v, want ErrInvalidReorgedPayout", err)
	}
}
