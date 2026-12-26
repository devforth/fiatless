package confirmationworker

import (
	"context"
	"testing"
	"time"
)

// A write whose effects outlast its lease is leased effectWriteBudget an effect.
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
