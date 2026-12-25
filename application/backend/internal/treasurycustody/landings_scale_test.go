package treasurycustody

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// Payouts the evaluation has to look at, out of settledPayouts settled ones at or below the reading.
const settledPayouts = 20000

// The evaluation of a reading on a network with 20,000 settled payouts, on statistics from before them, on none and on
// fresh ones, reads only the one payout still waiting: what it read of the payouts, their intents, transactions and
// postings stays a handful of rows.
func TestTheEvaluationReadsOnlyTheLandingsStillWaiting(t *testing.T) {
	testutil.Budget(t)
	n := seedTotalsNetwork(t, "tron", "TLandingsScaleTreasury00000000001",
		[]string{"TLandingsScaleDeposit000000000001"}, "TLandingsScaleStranger0000000001", 1450)
	db := n.db
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (gen_random_uuid(), ?, 'live:tron:canonical:v1', 41, 1)`, n.network)
	waiting, hash := n.signPayout(t, db, n.native)
	n.land(t, db, hash, 30)
	testutil.MustExec(t, db, `ANALYZE`)
	tables := []string{"withdrawals", "signed_transaction_intents", "chain_transactions", "ledger_postings"}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		SELECT md5('landings-scale-t' || i)::uuid, ?, 'c' || lpad(to_hex(i), 63, '0'), ?, 20, ?, 'confirmed', true, ?, ?,
		       1, 1, 0, 100, 20, now(), now(), false
		  FROM generate_series(1, ?) AS i`,
		n.network, n.blocks[20], n.hash(20), n.policyID, n.policyVersion, settledPayouts)
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, chain_transaction_id, completed_at, requested_by, external_id)
			SELECT md5('landings-scale-w' || i)::uuid, ?, ?, 1, 'address', 'TTotalsPayoutDestination0000000001',
			       'normal', 'confirmed', NULL, 'c' || lpad(to_hex(i), 63, '0'), now(), md5('landings-scale-t' || i)::uuid,
			       now(), 'landings-scale', gen_random_uuid()::text
			  FROM generate_series(1, ?) AS i`, n.network, n.native, settledPayouts)
	})
	testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				signer_key_reference, signed_by, signed_at, tron_expiration)
			SELECT md5('landings-scale-i' || i)::uuid, md5('landings-scale-w' || i)::uuid, ?, ?, 1, 1, 'tron', '{}',
			       'c' || lpad(to_hex(i), 63, '0'), '\x01', decode('c' || lpad(to_hex(i), 63, '0'), 'hex'), 'key',
			       'landings-scale', now(), now()
			  FROM generate_series(1, ?) AS i`, n.network, n.native, settledPayouts)
	})
	testutil.MustExec(t, db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role, source_type,
			withdrawal_id, created_by, effective_at)
		SELECT gen_random_uuid(), ?, ?, ?, 'debit', 1, 'principal', 'withdrawal_settlement',
		       md5('landings-scale-w' || i)::uuid, 'landings-scale', now()
		  FROM generate_series(1, ?) AS i`, n.account, n.network, n.native, settledPayouts)

	for _, state := range []struct{ label, sql string }{
		{"statistics from before the payouts", ""},
		{"no statistics", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		                    WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
		{"fresh statistics", `ANALYZE`},
	} {
		if state.sql != "" {
			testutil.MustExec(t, db, state.sql)
		}
		var reason, taken string
		var read, readTaken int64
		started := time.Now()
		if err := db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL statement_timeout = '20s'`)
			before := testutil.RowsRead(t, tx, tables...)
			evaluation, err := Evaluate(tx, quietPaths, n.network, n.native, 40, "")
			reason, read = evaluation.Reason, testutil.RowsRead(t, tx, tables...)-before
			if err != nil {
				return err
			}
			// A reorg takes one of the settled payouts, for this evaluation only.
			testutil.MustExec(t, tx, `SAVEPOINT settled`)
			testutil.MustExec(t, tx, `
				UPDATE chain_transactions SET state = 'reverted', reverted_at = now(), required_position = NULL,
				       inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
				       current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0
				 WHERE id = md5('landings-scale-t1')::uuid`)
			before = testutil.RowsRead(t, tx, tables...)
			evaluation, err = Evaluate(tx, quietPaths, n.network, n.native, 40, "")
			taken, readTaken = evaluation.Reason, testutil.RowsRead(t, tx, tables...)-before
			if err != nil {
				return err
			}
			return tx.Exec(`ROLLBACK TO SAVEPOINT settled`).Error
		}); err != nil {
			t.Fatalf("%s: evaluate: %v", state.label, err)
		}
		t.Logf("%s: both evaluations took %s, reading %d rows of the payouts' tables, then %d", state.label,
			time.Since(started).Round(time.Millisecond), read, readTaken)
		if reason != ReasonPayoutUnsettled {
			t.Fatalf("%s: reason %q, want %q for payout %s", state.label, reason, ReasonPayoutUnsettled, waiting)
		}
		if taken != ReasonPayoutOffChain || readTaken > 40 {
			t.Fatalf("%s: reason %q after %d rows with one settled payout off chain, want %q beside %d settled",
				state.label, taken, readTaken, ReasonPayoutOffChain, settledPayouts)
		}
		if read > 20 {
			t.Fatalf("%s: the evaluation read %d rows of the payouts' tables for the one payout waiting, beside %d "+
				"settled", state.label, read, settledPayouts)
		}
	}
}
