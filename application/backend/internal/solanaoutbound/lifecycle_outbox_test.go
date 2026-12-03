package solanaoutbound

import (
	"context"
	"testing"
)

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
	`, f.withdrawalID); got != "payout.broadcast=1,payout.confirmed=1,"+
		"payout.confirming=1,payout.queued=1" {
		t.Fatalf("lifecycle events = %s, want exactly one per transition, none for signing", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE withdrawal.id = ? AND event.event_type = 'payout.confirmed'
		   AND event.payload ->> 'tx_hash' = withdrawal.tx_hash
		   AND event.payload ->> 'transaction_id' = withdrawal.chain_transaction_id::text
		   AND event.payload ->> 'asset_id' = withdrawal.chain_asset_id::text
		   AND event.payload ->> 'amount' = withdrawal.amount::text
	`, f.withdrawalID); got != "1" {
		t.Fatal("the confirmed event does not carry the hash, the transaction and the amount the trigger states")
	}
}
