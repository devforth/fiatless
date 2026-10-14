package confirmationworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
)

// Off EVM a payout's lane links it as it settles, after its transaction confirmed, and the docs send such a payout's
// followers to its withdrawal.* events: the confirming step leaves a Tron payout to its lane and announces nothing.
func TestTheConfirmingStepLeavesANonEVMPayoutToItsLane(t *testing.T) {
	fixture := seedTronNetwork(t)
	execution, err := fixture.store.Claim(context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}
	transactionID := landTronPayoutPastTheCount(t, fixture, prepared.TxHash)

	processor, err := NewProcessor(fixture.db, "tron-payout-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("confirm the payout's transaction: %v", err)
	}
	var state struct {
		Transaction string `gorm:"column:transaction"`
		Payout      string `gorm:"column:payout"`
		Roles       int64  `gorm:"column:roles"`
		Events      int64  `gorm:"column:events"`
	}
	read := func() {
		t.Helper()
		if err := fixture.db.Raw(`
			SELECT (SELECT state FROM chain_transactions WHERE id = ?) AS transaction,
			       (SELECT status FROM withdrawals WHERE id = ?) AS payout,
			       (SELECT count(*) FROM project_chain_transaction_roles WHERE chain_transaction_id = ?) AS roles,
			       (SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction') AS events`,
			transactionID, fixture.withdrawalID, transactionID).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
	}
	read()
	if state.Transaction != "confirmed" || state.Payout != "broadcast" || state.Roles != 0 || state.Events != 0 {
		t.Fatalf("after the confirming step: %+v, want the transaction confirmed and the payout left broadcast, "+
			"unseen and unannounced", state)
	}
	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron payout: %v", err)
	}
	read()
	if state.Payout != "confirmed" || state.Events != 0 {
		t.Fatalf("after its lane settled it: %+v, want it confirmed with no transaction event", state)
	}
}

// The payout's transaction as the live scanner stores it, and the scanner already past its count.
func landTronPayoutPastTheCount(t *testing.T, fixture tronReorgFixture, txHash string) uuid.UUID {
	t.Helper()
	blockHash, blockID := strings.Repeat("5b", 32), uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, fixture.blockchainID, blockHash, strings.Repeat("5c", 32))
	policyID, required, version := ConfirmationPolicyHead(t, fixture.db, fixture.blockchainID)
	transactionID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, fee, raw_fee, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, 42, ?, 'detected', true, ?, 0.1, '100000', ?, ?, 'count', ?, 0, ?, 0, now(), false)`,
		transactionID, fixture.blockchainID, txHash, blockID, blockHash, fixture.signer.Address(),
		policyID, version, required, required)
	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical', 'provisional', 1, now())`,
		eventID, fixture.blockchainID, blockID, blockHash, transactionID, "tron:"+txHash+":fee", txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES (?, ?, ?, ?, 0, ?, ?, -0.1, '-100000', 'fee')`,
		uuid.New(), fixture.blockchainID, eventID, "payer:"+fixture.signer.Address(), fixture.assetID,
		fixture.signer.Address())
	testutil.RecordPayoutTransfer(t, fixture.db, transactionID)
	mustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, observed_position = ? WHERE blockchain_id = ?`,
		42+required, 41+required, fixture.blockchainID)
	return transactionID
}
