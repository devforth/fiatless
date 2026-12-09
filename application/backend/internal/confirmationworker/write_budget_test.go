package confirmationworker

import (
	"context"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Round 28's R28-SCALE-DENSE-CONFIRM: one transaction of more effects than the write lease covers was cut on every run
// and never confirmed. Its write now gets 2 ms an effect once claimed: 2,000 transfers waiting 1.5 s on a lock confirm
// under a 0.5 s lease, where 50 waiting the same are still cut.
func TestADenseTransactionsWriteGetsItsEffectsBudget(t *testing.T) {
	testutil.Budget(t)
	for _, cell := range []struct {
		transfers int
		cut       bool
	}{{2000, false}, {50, true}} {
		f := seedEVMCustomersOn(t, "97")
		dust := dustPayment(f, f.customerA, cell.transfers)
		node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
			payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
			started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
		_, run := bscScanner(t, f, node)
		node.move("a", 15)
		runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
		mustExec(t, f.db, `
			INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata, created_at, updated_at)
			VALUES (gen_random_uuid(), ?, ?, 'active', '{}', now(), now())`, f.blockchainID, f.token)
		processor, err := NewProcessor(runtimeConnection(t, f.db), "write-budget")
		if err != nil {
			t.Fatal(err)
		}
		processor.writeLease = 500 * time.Millisecond
		// The write waits on the token's account until 1.5 s after the run ends.
		holder := f.db.Begin()
		if err := holder.Exec(`SELECT 1 FROM ledger_accounts WHERE chain_asset_id = ? FOR UPDATE`,
			f.token).Error; err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		deadline, _ := ctx.Deadline()
		go func() {
			time.Sleep(time.Until(deadline) + 1500*time.Millisecond)
			holder.Rollback()
		}()
		result, err := Drain(ctx, processor, f.blockchainID, chainevm.Stream,
			runtimeconfig.DefaultConfirmationDrainMaxTransactions)
		cancel()
		if cell.cut {
			if result.Processed != 0 || err == nil {
				t.Fatalf("%d transfers held past the lease: %+v, %v; want the write cut", cell.transfers, result, err)
			}
			waitUntilClaimable(t, f.db, f.blockchainID, dust.TxHash)
			continue
		}
		if err != nil || result.Processed != 1 {
			t.Fatalf("%d transfers held past the lease: %+v, %v; want them confirmed inside their budget",
				cell.transfers, result, err)
		}
		if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "confirmed" ||
			got.Effects != int64(cell.transfers) {
			t.Fatalf("%d transfers: %+v, want each posted once", cell.transfers, got)
		}
	}
}

// The same rule without a clock: a write whose effects outlast its lease is leased effectWriteBudget an effect.
func TestAClaimedWriteIsLeasedItsEffectsBudget(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "effect-sized-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	var effects int64
	if err := f.db.Raw(`
		SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?`, f.transactionID).Scan(&effects).Error; err != nil || effects < 2 {
		t.Fatalf("the transaction holds %d effects (%v), want more than one", effects, err)
	}
	processor.writeLease = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	write, cancelWrite := processor.writeContext(ctx)
	defer cancelWrite()
	if err := write.fit(f.db, f.transactionID, 0); err != nil {
		t.Fatal(err)
	}
	if want := time.Duration(effects) * effectWriteBudget; write.lease != want {
		t.Fatalf("a write of %d effects under a 1 ms lease is leased %s, want %s", effects, write.lease, want)
	}
}
