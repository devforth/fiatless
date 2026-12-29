package confirmationworker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A write whose effects outlast its lease is leased effectWriteBudget an effect, and lives as long; late work's too.
func TestAClaimedWriteIsLeasedItsEffectsBudget(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "effect-sized-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
		                           raw_amount, kind)
		SELECT gen_random_uuid(), effect.blockchain_id, effect.event_id, 'more:' || n, 1000 + n, effect.chain_asset_id,
		       'TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb', 1, '1000000', effect.kind
		  FROM (SELECT * FROM chain_effects WHERE event_id IN (
		            SELECT id FROM chain_events WHERE chain_transaction_id = ?) LIMIT 1) AS effect,
		       generate_series(1, 1000) AS n`, f.transactionID)
	// Its second event holds none, and a stranger's effects count for no other write.
	f.confirmedCopy(t, "7d")
	mustExec(t, f.db, `
		INSERT INTO chain_events
		SELECT (jsonb_populate_record(event, jsonb_build_object('id', gen_random_uuid(), 'event_key', event_key || ':2'))).*
		  FROM chain_events AS event WHERE chain_transaction_id = ? LIMIT 1`, f.transactionID)
	var effects int64
	if err := f.db.Raw(`
		SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?`, f.transactionID).Scan(&effects).Error; err != nil || effects < 1000 {
		t.Fatalf("the transaction holds %d effects (%v), want a thousand and more", effects, err)
	}
	processor.writeLease = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	end, _ := ctx.Deadline()
	write, cancelWrite := processor.writeContext(ctx)
	defer cancelWrite()
	if err := write.fit(f.db, f.transactionID, 0); err != nil {
		t.Fatal(err)
	}
	want := time.Duration(effects) * effectWriteBudget
	if write.lease != want {
		t.Fatalf("a write of %d effects under a 500 ms lease is leased %s, want %s", effects, write.lease, want)
	}
	unsized, cancelUnsized := processor.writeContext(ctx)
	defer cancelUnsized()
	<-unsized.Done()
	if early := time.Until(end.Add(processor.writeLease)); early > 0 {
		t.Fatalf("a write ended %s before the 500 ms its lease gives it past the run", early)
	}
	time.Sleep(time.Until(end.Add(processor.writeLease + 300*time.Millisecond)))
	if err := write.Err(); err != nil {
		t.Fatalf("the write ended at its first lease, not at the %s it was given: %v", write.lease, err)
	}
	select {
	case <-write.Done():
	case <-time.After(time.Until(end.Add(write.lease + 5*time.Second))):
		t.Fatalf("the write outlived its lease of %s", write.lease)
	}

	mustExec(t, f.db, `INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		SELECT id, blockchain_id, 'deposit' FROM chain_transactions WHERE id = ?`, f.transactionID)
	run, cancelRun := context.WithTimeout(t.Context(), time.Minute)
	defer cancelRun()
	late, cancelLate := processor.writeContext(run)
	defer cancelLate()
	claimed, _, err := processor.lateWorkChunk(late, f.blockchainID, new([]uuid.UUID))
	if err != nil || claimed != f.transactionID || late.lease != want {
		t.Fatalf("the late work claimed %s under a lease of %s (%v), want %s under %s", claimed, late.lease, err,
			f.transactionID, want)
	}
}
