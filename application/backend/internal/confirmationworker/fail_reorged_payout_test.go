package confirmationworker

import (
	"context"
	"errors"
	"testing"
	"time"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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
	_, err = opstest.Fail(t, f.db, f.withdrawalID)
	opstest.RequireRefusal(t, err, ops.FailPayoutStands, "the door on a payout that stands")
	f.rewind(t, landed.Block)

	// The bytes may still land: the door and the schema refuse, and nothing moves.
	_, err = opstest.Fail(t, f.db, f.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "the door before the proof")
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
	failed, err := opstest.Fail(t, f.db, f.withdrawalID)
	if err != nil || failed.Status != "failed" || failed.WithdrawalID != f.withdrawalID || failed.ReleasedHolds != 0 {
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
	_, err = opstest.Fail(t, f.db, f.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutEnded, "the door a second time")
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
			// Another attempt held less: no fee is measured against it.
			testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
				mustExec(t, tx, `
					INSERT INTO withdrawal_reservations
					SELECT (jsonb_populate_record(hold, '{"generation": 2, "amount": 0.000001, "status": "released",
					        "release_reason_code": "superseded", "released_by": "lane", "settlement_posting_id": null}' || jsonb_build_object(
					        'id', gen_random_uuid(), 'reservation_token', gen_random_uuid(), 'terminal_at', now()))).*
					  FROM withdrawal_reservations AS hold WHERE withdrawal_id = ?`, f.withdrawalID)
			})
			f.rewind(t, first.Block)
			feeSun := int64(420_000)
			if test.charged != "0.42" {
				feeSun = 765_000
			}
			second := f.payoutAt(t, 70, feeSun, false)
			writeAsScanner(t, f.db, f.blockchainID, second)
			_, err := opstest.Fail(t, f.db, f.withdrawalID)
			opstest.RequireRefusal(t, err, ops.FailPayoutStands, "the door before the landing confirms")
			f.confirmAt(t, 70)
			testutil.RequireRefusal(t, f.db.Exec(`
				UPDATE withdrawals
				   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
				       completed_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable",
				"fail the payout and keep its amount charged")
			var landed models.ChainTransaction
			if err := f.db.First(&landed, "id = ?", f.transactionID).Error; err != nil {
				t.Fatal(err)
			}
			byHand := f.db.Begin()
			defer byHand.Rollback()
			if err := (&Processor{workerID: "by hand"}).followCharge(byHand, &landed, f.withdrawalID, settledPrincipal,
				ledger.ExactAmount{}, time.Now()); err != nil {
				t.Fatalf("give the amount back: %v", err)
			}
			testutil.RequireRefusal(t, byHand.Exec(`
				UPDATE withdrawals
				   SET status = 'failed', failure_code = 'protocol_execution_failed', failure_message = 'by hand',
				       completed_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable",
				"fail a settled payout under another code than the door's")
			byHand.Rollback()

			failed, err := opstest.Fail(t, f.db, f.withdrawalID)
			if err != nil || failed.Status != "failed" {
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
			_, err = opstest.Fail(t, f.db, f.withdrawalID)
			opstest.RequireRefusal(t, err, ops.PayoutEnded, "the door a second time")
			// A reorg takes the failed landing too: the settled fee stands, the amount given back does not return.
			f.rewind(t, second.Block)
			if got := settledByRole(t, f.db, f.withdrawalID); got != "network_fee=0.42 principal=0" {
				t.Fatalf("off chain again the failed payout's settlement charges %q, want its fee alone", got)
			}
			writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 200, feeSun, false))
			f.confirmAt(t, 200)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("landed once more the failed payout charges %s, want the fee alone, %s", charged, test.charged)
			}
		})
	}
}

// Off chain for good after a dearer failure, the fee stands again behind two reversals: the door gives that one back.
func TestTheDoorGivesBackAFeeThatFollowedALanding(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
	f.rewind(t, f.reincludeAt(t, first.Block, 70, 765_000, false).Block)
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, chaintron.Stream, chaintron.AbsenceProofDepth)
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() + interval '1 hour' WHERE status = 'canonical'`)

	// The schema takes the payout as failed once both its charges are back, and not with either still charged.
	var reorged models.ChainTransaction
	if err := f.db.First(&reorged, "id = ?", f.transactionID).Error; err != nil {
		t.Fatal(err)
	}
	giveBack := func(charge settledCharge) func(tx *gorm.DB) error {
		return func(tx *gorm.DB) error {
			return (&Processor{workerID: "by hand"}).followCharge(tx, &reorged, f.withdrawalID, charge,
				ledger.ExactAmount{}, time.Now())
		}
	}
	fail := exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	testutil.RequireRefusal(t, tryAsRuntime(t, f.db, giveBack(settledPrincipal), fail), "55000",
		"terminal withdrawal is immutable", "fail the dead payout with its fee still charged")
	testutil.RequireRefusal(t, tryAsRuntime(t, f.db, giveBack(settledFee), fail), "55000",
		"terminal withdrawal is immutable", "fail the dead payout with its amount still charged")
	if err := tryAsRuntime(t, f.db, giveBack(settledPrincipal), giveBack(settledFee), fail); err != nil {
		t.Fatalf("fail the dead payout with both its charges back: %v", err)
	}

	if failed, err := opstest.Fail(t, f.db, f.withdrawalID); err != nil || failed.Status != "failed" {
		t.Fatalf("the door = %+v, %v; want the payout failed as one that can land no more", failed, err)
	}
	if got := settledByRole(t, f.db, f.withdrawalID); got != "network_fee=0 principal=0" {
		t.Fatalf("after the door the settlement charges %q, want nothing", got)
	}
}

// Every other payout is refused: one the chain failed, one that has no proof its bytes are dead, and no payout at all.
func TestTheDoorRefusesAPayoutItHasNoGroundToFail(t *testing.T) {
	t.Parallel()
	xrpl := settleXRPLLane(t, false, true)
	projectCanonicalOrphan(t, xrpl.db, xrpl.transactionID, "reorg-projector")
	_, err := opstest.Fail(t, xrpl.db, xrpl.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "the door on an XRPL payout off chain")
	if _, err := opstest.Fail(t, xrpl.db, uuid.New()); !errors.Is(err, ops.ErrConsoleDoorNotFound) {
		t.Fatalf("the door on no payout = %v, want ErrConsoleDoorNotFound", err)
	}
	failed := settleXRPLLane(t, false, false)
	projectCanonicalOrphan(t, failed.db, failed.transactionID, "reorg-projector")
	_, err = opstest.Fail(t, failed.db, failed.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutEnded, "the door on a failed payout")
}
