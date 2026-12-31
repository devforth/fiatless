package tronoutbound

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout's first send was proven dead and its holds given back; a reorg then takes 10 of the 64 blocks over that
// proof. While it cannot be read again, a claim that ends before it signs does not report the payout failed: it waits,
// for no more than its attempts, the payout behind it goes out, and it ends once the chain is read past the proof.
func TestAPayoutIsNotFailedUnsignedWhileItsEarlierSendIsUnproven(t *testing.T) {
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	f.withdrawalID = token.withdrawalID
	execution, err := f.store.Claim(context.Background(), "tron-worker", f.networks(), 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, SigningRequest{
		Reference: ReferenceBlock{Number: 1, ID: reference}, ExpirationAfter: 2 * time.Second,
		MaximumFeeSun: big.NewInt(1_100_000), FeeLimitSun: 700_000, ProviderID: "tron-node"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, func(context.Context, []byte) (SendOutcome, string, error) {
		return SendAccepted, "SUCCESS", nil
	}); err != nil {
		t.Fatal(err)
	}
	f.waitForExpiry(t, prepared.Expiration)
	f.requireRequeued(t)

	tip := f.scalar(t, `SELECT next_position - 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		f.blockchainID, chaintron.Stream)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT ?, blockchain_id, ?, ?, ?, block_time, 'canonical' FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		uuid.New(), tip-10, tronBlockID(tip-10), tronBlockID(tip-11), f.blockchainID, tip)
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chaintron.Stream, tip-10)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
	if got := f.text(t, `SELECT payout_can_land_no_more(?)::text`, f.withdrawalID); got != "false" || f.activeHolds(t) != 0 {
		t.Fatalf("premise: can land no more = %s with %d holds, want false and none", got, f.activeHolds(t))
	}

	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count + 2 WHERE id = ?`, f.withdrawalID)
	next := f.seedPayout(t, f.assetID, "1")
	node := &treasuryNode{trx: plentySun, tokens: plentySun, simulate: func(string) error { return errTokenRevert }}
	f.shippedWorker(t, node, func(worker *Worker) {
		for range 5 {
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
			f.cycle(t, worker, 1)
		}
		if got := f.text(t, refusedPayout, f.withdrawalID); got != "queued/-/3/1/0/-" {
			t.Fatalf("the payout is %s while its earlier send is not proven dead, want it queued", got)
		}
		if got := f.payoutStates(t, []uuid.UUID{next}); got != "broadcast/1" {
			t.Fatalf("the payout behind it is %s, want sent", got)
		}
		f.ingestPastExpiry(t)
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("end it once its send is proven dead again: %v", err)
		}
	})
	if got := f.payoutStates(t, []uuid.UUID{f.withdrawalID}); got != "failed/3" {
		t.Fatalf("the payout is %s once its send is proven dead again, want failed", got)
	}
}

// The scanner goes stale between a recovery's proof that a send is dead and the release of its holds: the schema keeps
// the holds and the payout as they are, the pass reports it, and the next passes end both dead sends, each for the one
// attempt it used.
func TestAHoldReleaseTheSchemaRefusesLeavesThePayoutsForTheNextPass(t *testing.T) {
	f := newAdoptionFixture(t)
	other := f.seedPayout(t, f.assetID, "1")
	payouts := []uuid.UUID{f.withdrawalID, other}
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.cycle(t, f.shortWindowWorker(t, f.store, node, "tron-worker"), len(payouts))
	if got := f.payoutStates(t, payouts); got != "broadcast/1" {
		t.Fatalf("premise: the payouts are %s, want both sent", got)
	}
	var expiration time.Time
	if err := f.db.Raw(`SELECT max(tron_expiration) FROM signed_transaction_intents`).Row().Scan(&expiration); err != nil {
		t.Fatal(err)
	}
	f.waitForExpiry(t, expiration)

	mustExec(t, f.db, `
		CREATE FUNCTION test_go_stale() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE chain_sync_checkpoints SET scanner_stale = true WHERE blockchain_id = NEW.blockchain_id;
			RETURN NEW;
		END $$`)
	mustExec(t, f.db, `
		CREATE TRIGGER a_test_go_stale BEFORE UPDATE ON withdrawal_reservations
		FOR EACH ROW WHEN (NEW.status = 'released') EXECUTE FUNCTION test_go_stale()`)
	const held = `
		SELECT string_agg(DISTINCT payout.status || '/' || payout.attempt_count || '/' || (
		           SELECT count(*) FROM withdrawal_reservations AS hold
		            WHERE hold.withdrawal_id = payout.id AND hold.status = 'active'), ',')
		  FROM withdrawals AS payout WHERE payout.id IN ?`
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		testutil.RequireRefusal(t, worker.RecoverExpired(context.Background()), "55000",
			"a payout hold is released only once nothing the payout signed can land", "the pass the scanner went stale in")
		if got := f.text(t, held, payouts); got != "broadcast/1/2" {
			t.Fatalf("after the refusal the payouts are %s, want both sent and held as before", got)
		}
		mustExec(t, f.db, `DROP TRIGGER a_test_go_stale ON withdrawal_reservations`)
		for range payouts {
			if err := worker.RecoverExpired(context.Background()); err != nil {
				t.Fatalf("the next pass: %v", err)
			}
		}
	})
	if got := f.text(t, held, payouts); got != "queued/1/0" {
		t.Fatalf("after the next passes the payouts are %s, want both queued again and holding nothing", got)
	}
}
