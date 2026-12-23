package tronoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Under All manual the api's database password alone queues a gas top-up to an address that is no deposit: the
// treasury signs nothing, and the wallet's asset is set aside.
func TestATopUpItsDepositKeyDoesNotDeriveIsNeverSigned(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	mustExec(t, f.db, `UPDATE payout_approval_settings SET mode = 'manual'`)
	// Index 9's address, recorded at the path of index 777777.
	wallet, topUp, _ := testutil.ForgeGasTopUp(t, f.db, f.blockchainID, f.generator.GetDerivationPath(195, 0, 0, 777777),
		f.addressAt(t, 9), "40")
	node := &treasuryNode{trx: plentySun, held: map[string]int64{f.addressAt(t, 9): 0}}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
	if got, want := f.text(t, sweepState, topUp),
		"failed deposit_key_mismatch deposit_key_mismatch attempts=1 intents=0 holds=-"; got != want || node.sent != 0 {
		t.Fatalf("the forged top-up = %q with %d sent, want %q", got, node.sent, want)
	}
	if got := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); got !=
		"operator_attention/1/deposit_key_mismatch" {
		t.Fatalf("the forged wallet's asset is %s, want it set aside for an operator", got)
	}
}

// A stopped process is no mismatch: the top-up goes back to the queue with its attempt refunded.
func TestATopUpWhoseKeyCheckIsInterruptedWaitsRefunded(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 12)
	topUp, _ := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
	node := &treasuryNode{trx: plentySun}
	// As the owner: a cancelled context poisons the pinned connection a role switch uses.
	worker := f.treasuryWorker(t, f.store, node)
	due, err := f.store.dueTreasuryAssets(t.Context(), f.networks())
	if err != nil {
		t.Fatal(err)
	}
	treasury, err := worker.readTreasury(t.Context(), due)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := f.store.claimFundable(t.Context(), "tron-treasury", f.networks(), time.Minute, treasury,
		worker.config.MaximumFeeSun)
	if err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if ended, err := worker.refuseUnderivedTopUp(stopped, *execution); !ended || err == nil {
		t.Fatalf("an interrupted check answered %v (%v), want the claim deferred", ended, err)
	}
	if got, want := f.text(t, sweepState, topUp),
		"queued - signing_interrupted attempts=0 intents=0 holds=-"; got != want || node.sent != 0 {
		t.Fatalf("the top-up = %q with %d sent, want %q", got, node.sent, want)
	}
}
