package server

import (
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout as settlement left it on transactionID, then the chain; an EVM one holds nonce unless it is 0.
func (n *moneyNetwork) settledPayout(t *testing.T, status, hash string, transactionID uuid.UUID, nonce int) {
	t.Helper()
	id := uuid.New()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				tx_hash, chain_transaction_id, broadcast_at, completed_at, failure_code, failure_message, attempt_count,
				requested_by, external_id, next_attempt_at
			) VALUES (?, ?, ?, 1, 'address', ?, 'normal', ?, ?, ?, now(), now(), ?, ?, 1, 'money-test', ?, NULL)`,
			id, n.blockchainID, n.assetID, moneyTreasury, status, hash, transactionID,
			sql.NullString{String: "protocol_execution_failed", Valid: status == "failed"},
			sql.NullString{String: "off chain gauge test", Valid: status == "failed"}, id.String())
	})
	if nonce > 0 {
		n.allocateNonce(t, id, nonce)
	}
	n.signedIntent(t, id, hash)
}

func (n *moneyNetwork) allocateNonce(t *testing.T, withdrawal uuid.UUID, nonce int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, n.db, "evm_nonce_allocations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (gen_random_uuid(), ?, ?, 100) ON CONFLICT DO NOTHING`, n.blockchainID, moneyTreasury)
		testutil.MustExec(t, tx, `
			INSERT INTO evm_nonce_allocations (
				id, nonce_state_id, blockchain_id, address, withdrawal_id, generation, nonce, allocation_fencing_token,
				withdrawal_fencing_token, allocated_by, status, signed_at, broadcast_at)
			SELECT gen_random_uuid(), state.id, state.blockchain_id, state.address, ?, 1, ?, ?, 1, 'money-test',
			       'confirmed', now(), now()
			  FROM evm_account_nonce_states AS state
			 WHERE state.blockchain_id = ? AND state.address = ?`, withdrawal, nonce, nonce, n.blockchainID, moneyTreasury)
	})
}

// Other transactions are proven to hold the nonces.
func (n *moneyNetwork) takeNonces(t *testing.T, nonces string) {
	t.Helper()
	head := n.checkpoint(t, 0, 0, false)
	testutil.WithTriggersDisabled(t, n.db, "chain_sync_checkpoints", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_sync_checkpoints SET stream = 'live:evm:canonical:v1', next_position = ?
			WHERE blockchain_id = ?`, head.position+10, n.blockchainID)
	})
	testutil.WithTriggersDisabled(t, n.db, "evm_nonce_consumption_proofs", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_nonce_consumption_proofs (blockchain_id, address, nonce, block_id, block_position, block_hash,
			                                          account_nonce, provider, observed_by, followed_reorg_depth)
			SELECT blockchain_id, ?, nonce, id, position, block_hash, 5, 'money-test', 'money-test', 1
			  FROM chain_blocks, unnest(CAST(? AS int[])) AS nonce WHERE id = ?`, moneyTreasury, nonces, head.blockID)
	})
}

// OutboundReconciliationNeedsAnOperator watches this gauge: a confirmed payout a reorg took, and a failed EVM one whose
// nonce stays empty below the next payout, until something is on chain in its place; and a sweep, whose address waits.
func TestTheOffChainGaugeCountsThePayoutsAReorgTook(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	series := `fiatless_payouts_off_chain{network="` + n.code() + `",network_id="` + n.blockchainID.String() + `"}`
	settle := func(status, state string, nonce int) string {
		hash := "0x" + n.hash()
		n.settledPayout(t, status, hash, n.transaction(t, hash, state, true, 0), nonce)
		return hash
	}
	settle("confirmed", "confirmed", 1)
	settle("failed", "confirmed", 2)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)

	taken := settle("confirmed", "reverted", 3)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
	settle("failed", "reverted", 4)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 2, 0)

	// A person still has the confirmed one to fail.
	n.takeNonces(t, "{3,4}")
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)

	// Another version of the first payout lands and fails: nobody is paid. Then one that may have paid lands.
	var payout uuid.UUID
	if err := db.Raw(`SELECT id FROM withdrawals WHERE tx_hash = ?`, taken).Row().Scan(&payout); err != nil {
		t.Fatal(err)
	}
	failed := "0x" + n.hash()
	n.signedIntent(t, payout, failed)
	testutil.MustExec(t, db, `UPDATE chain_transactions SET succeeded = false WHERE id = ?`,
		n.transaction(t, failed, "confirming", true, 0))
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
	version := "0x" + n.hash()
	n.signedIntent(t, payout, version)
	n.transaction(t, version, "confirming", true, 0)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)

	// A settled sweep a reorg took counts too: its address waits for it.
	sweep := n.endedSweep(t, n.depositWallet(t), n.assetID, "confirmed", time.Hour)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
	n.signedIntent(t, sweep, n.hash())
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET chain_transaction_id = (SELECT id FROM chain_transactions
			WHERE tx_hash = ?) WHERE id = ?`, taken, sweep)
		testutil.MustExec(t, tx, `UPDATE withdrawals SET chain_transaction_id = NULL, status = 'broadcast',
			completed_at = NULL WHERE id = ?`, payout)
	})
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
}

// The scrape reads the gauge from the reverted transactions, whatever the statistics say: from before the settled
// payouts, or none, it read the network's transactions for each of them and lost the whole scrape to its deadline.
func TestTheOffChainGaugeLeavesTheSettledPayoutsAlone(t *testing.T) {
	t.Parallel()
	const settled = 3000
	db, n := evmMoneyNetwork(t)
	for nonce, state := range map[int]string{1: "confirmed", 2: "reverted"} {
		hash := "0x" + n.hash()
		n.settledPayout(t, "confirmed", hash, n.transaction(t, hash, state, true, 0), nonce)
	}
	testutil.MustExec(t, db, `ANALYZE`)
	var kept uuid.UUID
	if err := db.Raw(`SELECT payout.id FROM withdrawals AS payout JOIN chain_transactions AS landed
		ON landed.id = payout.chain_transaction_id AND landed.state = 'confirmed'`).Row().Scan(&kept); err != nil {
		t.Fatal(err)
	}
	testutil.SettledCopies(t, db, kept, settled)
	tables := []string{"withdrawals", "signed_transaction_intents", "evm_nonce_allocations", "chain_transactions"}
	for _, statistics := range []string{"from before the payouts", "none"} {
		if statistics == "none" {
			testutil.MustExec(t, db, `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
				WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL statement_timeout = '20s'`)
			before := testutil.RowsRead(t, tx, tables...)
			var network string
			var count int
			if err := tx.Raw(payoutsOffChainSQL).Row().Scan(&network, &count); err != nil {
				return err
			}
			read := testutil.RowsRead(t, tx, tables...) - before
			t.Logf("statistics %s: the gauge took %d rows", statistics, read)
			if count != 1 || read > 40 {
				t.Errorf("statistics %s: %d payouts off chain from %d rows, want 1 beside %d settled", statistics, count,
					read, settled)
			}
			return nil
		}); err != nil {
			t.Fatalf("statistics %s: %v", statistics, err)
		}
	}
}
