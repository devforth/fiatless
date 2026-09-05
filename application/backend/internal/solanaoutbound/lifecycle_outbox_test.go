package solanaoutbound

import (
	"context"
	"testing"
)

// TestTheLifecycleTriggerAnnouncesEverySolanaTransitionExactlyOnce.
//
// Migration 8's withdrawals_lifecycle_outbox trigger writes one outbox event
// per status transition, in the transaction that made it. This lane used to
// write its own terminal event beside it — under the same deduplication key,
// so the trigger's row was dropped ON CONFLICT and the merchant saw the Go
// payload, which named an `asset_id` where every other lane's event carries
// `amounts[0].chain_asset_id` and the amount. Deleting the writer must leave
// the count per transition at exactly one, and the terminal event must say
// what was paid, with which transaction.
func TestTheLifecycleTriggerAnnouncesEverySolanaTransitionExactlyOnce(t *testing.T) {
	f := newFixture(t)
	prepared := f.accepted(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}

	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(event_type || '=' || events, ',' ORDER BY event_type), '<none>')
		  FROM (SELECT event_type, count(*) AS events FROM outbox_events
		         WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		         GROUP BY event_type) AS counted
	`, f.withdrawalID); got != "withdrawal.broadcast=1,withdrawal.confirmed=1,"+
		"withdrawal.confirming=1,withdrawal.queued=1,withdrawal.signing=1" {
		t.Fatalf("lifecycle events = %s, want exactly one per transition", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE withdrawal.id = ? AND event.event_type = 'withdrawal.confirmed'
		   AND event.payload ->> 'tx_hash' = withdrawal.tx_hash
		   AND event.payload ->> 'transaction_id' = withdrawal.chain_transaction_id::text
		   AND event.payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'chain_asset_id', withdrawal.chain_asset_id::text,
		           'amount', withdrawal.raw_amount))
	`, f.withdrawalID); got != "1" {
		t.Fatal("the confirmed event does not carry the hash, the transaction and the amount the trigger states")
	}
}
