package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Before: no door settled an XRPL payout the old database paid after the restore point; the recovery stayed open with
// every network held, and the restored lane paid it again at the account's next sequence once accepted. Now it settles
// on the validated transfer as the lane did.
func TestARestoredXRPLPayoutSettlesOnTheTransferThatPaidIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var point time.Time
	if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&point); err != nil {
		t.Fatal(err)
	}
	restore := testutil.Dump(t, f.db)

	// The old database pays it at sequence 7; the ledger validates it and the lane settles it.
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared, time.Second, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "rippled-1", nil
	}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	// The decoder burns the fee in its own event, outside the treasury's delta.
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at)
		SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
		       landed.inclusion_block_hash, landed.id, 'xrpl:' || landed.tx_hash || ':fee', landed.tx_hash,
		       'xrpl_transaction_fee', 'node', 'canonical', 'finalized', 1, now(), now(), now()
		  FROM chain_transactions AS landed WHERE landed.blockchain_id = ? AND landed.tx_hash = ?`,
		f.blockchainID, prepared.TxHash)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, 'fee:' || ?, 0, ?, ?, -landed.fee,
		       '-' || landed.raw_fee, 'fee'
		  FROM chain_events AS event JOIN chain_transactions AS landed ON landed.id = event.chain_transaction_id
		 WHERE event.blockchain_id = ? AND event.event_key = 'xrpl:' || ? || ':fee'`,
		treasuryAddress, f.assetID, treasuryAddress, f.blockchainID, prepared.TxHash)
	if err := f.store.SettleNext(ctx, "settler-1"); err != nil {
		t.Fatalf("the old database settles: %v", err)
	}
	settled := f.scalar(t, settledPayout, f.withdrawalID)
	if settled != "confirmed/-: - holds=network_fee:consumed,principal:consumed "+
		"postings=network_fee:0.000012,principal:12.5 events=withdrawal.confirmed" {
		t.Fatalf("premise: the old database settled %s", settled)
	}

	restoredDB := restore(t)
	restored := *f
	restored.db = restoredDB
	if restored.store, err = NewStore(restoredDB); err != nil {
		t.Fatal(err)
	}
	testutil.Replay(t, f.db, restoredDB, f.blockchainID, prepared.TxHash)
	runtime := func(door func(*gorm.DB) error) error {
		var err error
		testutil.WithPostgresRole(t, restoredDB, testutil.PostgresRuntimeRole, func(db *gorm.DB) { err = door(db) })
		return err
	}
	if err := runtime(func(db *gorm.DB) error {
		_, err := ops.BeginRecovery(ctx, db, ops.BeginRecoveryRequest{
			RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump before the send"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the restored lane claimed during the recovery: %v", err)
	}
	if err := runtime(func(db *gorm.DB) error {
		_, err := ops.MatchRecoveredPayout(ctx, db, ops.MatchRecoveredPayoutRequest{
			WithdrawalID: f.withdrawalID, TxHash: prepared.TxHash, Operator: "alice",
			Reason: "the old database's log shows sequence 7 sent it"})
		return err
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	if got := restored.scalar(t, settledPayout, f.withdrawalID); got != settled {
		t.Fatalf("the restored database settled %s, the old one %s", got, settled)
	}
	mustExec(t, restoredDB, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds)
		+ interval '5 minutes 1 second' WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
	mustExec(t, restoredDB, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		node_heads_observed_at = clock_timestamp()`)
	if err := runtime(func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
		return err
	}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if execution, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("after the accept the lane claimed %v (%v): the payout would be sent again", execution, err)
	}
}
