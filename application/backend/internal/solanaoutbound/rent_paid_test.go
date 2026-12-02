package solanaoutbound

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"fiatless/internal/testutil"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// One landing per block: the payout's transfer and fee, and the rent where its CreateIdempotent opened the account.
func (f *fixture) landAt(t *testing.T, txHash string, position int64, openedAccount bool) {
	t.Helper()
	blockHash := solana.HashFromBytes(bytes.Repeat([]byte{0x90 + byte(position%10)}, 32)).String()
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, solana.HashFromBytes(bytes.Repeat([]byte{0x8d}, 32)).String())
	feeDisplay := decimal.NewFromInt(testFee).Shift(-lamportDecimals).String()
	txID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) SELECT ?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?::numeric, ?,
		         head.policy_id, policy.version, 'count', policy.required_confirmation_count,
		         policy.required_confirmation_count, 0, 100, now(), now(), false, now(), now()
		    FROM confirmation_policy_heads AS head
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE head.blockchain_id = ?`,
		txID, f.blockchainID, txHash, blockID, position, blockHash, sourcePubkey,
		feeDisplay, strconv.Itoa(testFee), f.blockchainID)
	if openedAccount {
		testutil.RecordPayoutTransfer(t, f.db, txID)
	} else {
		testutil.RecordPayoutTransferToAnOpenAccount(t, f.db, txID)
	}
	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'solana_transaction_fee', 'node', 'canonical', 'finalized',
			(SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?), now(), now(), now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txID, "solana:"+txHash+":fee", txHash, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+sourcePubkey, f.nativeAssetID, sourcePubkey, feeDisplay,
		"-"+strconv.Itoa(testFee))
}

// Both payouts read the owner's token account missing at finalized, so both sign CreateIdempotent and hold its rent;
// the chain charged it once, to the transaction that opened the account.
func TestTwoTokenPayoutsToOneNewOwnerPostItsRentOnce(t *testing.T) {
	f := newSPLFixture(t)
	first := f.withdrawalID
	second := f.seedWithdrawalOf(t, f.assetID, 2, destinationPubkey, "1", "wallet_owner")
	node := &treasuryNode{treasury: fundedTreasury, rent: destinationRentLamports, tokens: 1_000_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 2; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("payout cycle %d: %v", cycle+1, err)
			}
		}
	})
	hashOf := func(id uuid.UUID) string {
		return f.scalar(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, id)
	}
	if node.sent != 2 || f.scalar(t, `SELECT string_agg(rent_lamports::text, ',') FROM solana_transaction_intents
		WHERE withdrawal_id IN (?, ?)`, first, second) != "2039280,2039280" {
		t.Fatalf("premise: %d sends, want both payouts signed to open the account", node.sent)
	}

	f.landAt(t, hashOf(first), 600_001, true)
	f.landAt(t, hashOf(second), 600_002, false)
	for round := 0; round < 2; round++ {
		if err := f.settleAsRuntime(t); err != nil {
			t.Fatalf("settle round %d: %v", round+1, err)
		}
	}
	for id, want := range map[uuid.UUID]string{
		first: "confirmed/-: - holds=account_rent:consumed,network_fee:consumed,principal:consumed " +
			"postings=network_fee:0.000005,principal:2.5,rent:0.00203928 events=payout.confirmed",
		second: "confirmed/-: - holds=account_rent:released:rent_not_charged,network_fee:consumed,principal:consumed " +
			"postings=network_fee:0.000005,principal:1 events=payout.confirmed",
	} {
		if got := f.scalar(t, settledPayout, id); got != want {
			t.Errorf("payout %s settled\n%s\nwant\n%s", id, got, want)
		}
	}

	// The schema holds the same line: no rent posts on the transaction that found the account open.
	err := f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, withdrawal_id, created_by, effective_at)
		SELECT gen_random_uuid(), hold.project_asset_account_id, hold.blockchain_id, hold.chain_asset_id, 'debit',
		       hold.amount, hold.raw_amount, 'rent', 'withdrawal_settlement', hold.withdrawal_id, 'settler-1',
		       clock_timestamp()
		  FROM withdrawal_reservations AS hold
		 WHERE hold.withdrawal_id = ? AND hold.purpose = 'account_rent'`, second).Error
	assertPostgresRefusal(t, err, "23514", "rent settlement requires the landed transaction to have paid the rent")
}
