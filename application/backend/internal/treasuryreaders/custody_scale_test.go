package treasuryreaders

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"gorm.io/gorm"
)

// count deposits at our deposit address, a transaction, event and effect each in blocks 1 to 89, as the live scanner
// wrote them ('detected') or once confirmed, on statistics from before them. The late work queue holds every one until
// the confirmation worker reads it.
func (f *fixture) waitingDeposits(t *testing.T, count int, state string) {
	t.Helper()
	current, remaining, progress, confirmedAt, finality := int64(0), int64(f.required), 0, "NULL", "provisional"
	if state == "confirmed" {
		current, remaining, progress, confirmedAt, finality = int64(f.required), 0, 100, "now()", "confirmed"
	}
	testutil.MustExec(t, f.db, `ANALYZE`)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at)
		SELECT md5('waiting' || i)::uuid, block.blockchain_id, 'f' || lpad(to_hex(i), 63, '0'), block.id,
		       block.position, block.block_hash, ?, true, ?, ?, ?, ?, ?, ?, `+confirmedAt+`, now(), false,
		       0, now(), now()
		  FROM generate_series(1, ?) AS i
		  JOIN chain_blocks AS block ON block.blockchain_id = ? AND block.position = 1 + i % 89
		   AND block.status = 'canonical'`,
		state, f.policyID, f.policyVersion, f.required, current, remaining, progress, count, f.networkID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT md5('waiting-event' || transaction.id)::uuid, transaction.blockchain_id, transaction.inclusion_block_id,
		       transaction.inclusion_position, transaction.inclusion_block_hash, transaction.id,
		       'waiting:' || transaction.tx_hash, transaction.tx_hash, 'custody_fixture_transfer', 'node', 'canonical',
		       ?, 1, now()
		  FROM chain_transactions AS transaction WHERE transaction.blockchain_id = ? AND transaction.tx_hash LIKE 'f%'`,
		finality, f.networkID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, 'waiting:0', 0, ?, ?, 0.000001, '0.000001',
		       'balance_delta'
		  FROM chain_events AS event WHERE event.blockchain_id = ? AND event.event_key LIKE 'waiting:%'`,
		f.native, f.family.ours, f.networkID)
}

// Attacker-sized: 20,000 deposits wait in the late work queue, confirmed or still confirming, on statistics from before
// them, on none and on fresh ones. The custody evaluation reads each waiting transaction's events by key alone: ANDed
// with an index that leads with the network, it read every event of the network once per waiting transaction, which took
// 8 s here and grows with their product.
func TestACustodyEvaluationReadsEachWaitingTransactionsEventsByKey(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 20,000 deposits")
	}
	for _, state := range []string{"confirmed", "detected"} {
		t.Run(state, func(t *testing.T) {
			f := seedNetwork(t, tronFamily)
			f.scanThrough(t, 100, nil)
			if err := Record(context.Background(), f.db, treasurycustody.Reading{
				BlockchainID: f.networkID, ChainAssetID: f.native, Position: 90, BlockHash: tronFamily.hash(90),
				Source: treasurycustody.SourceNode, TreasuryBalance: "5",
			}); err != nil {
				t.Fatal(err)
			}
			f.waitingDeposits(t, 20_000, state)
			for _, statistics := range []struct{ label, sql string }{
				{"statistics from before the deposits", ""},
				{"no statistics", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
				                    WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
				{"fresh statistics", `ANALYZE`},
			} {
				if statistics.sql != "" {
					testutil.MustExec(t, f.db, statistics.sql)
				}
				f.requireEvaluationByKey(t, statistics.label)
			}
		})
	}
}

func (f *fixture) requireEvaluationByKey(t *testing.T, statistics string) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE treasury_custody SET evaluated_at = NULL, unsettled_reason = NULL, treasury_counted = NULL
		 WHERE blockchain_id = ?`, f.networkID)
	db, statements := testutil.CaptureSQL(f.db)
	ctx, cancel := context.WithTimeout(context.Background(), confirmationworker.CustodyEvaluationInterval)
	defer cancel()
	started := time.Now()
	if err := treasurycustody.EvaluateDue(ctx, db, f.networkID, confirmationworker.PostingPaths(), 6); err != nil {
		t.Fatalf("%s: the custody evaluation after %s: %v", statistics, time.Since(started), err)
	}
	t.Logf("%s: the custody evaluation read 20,000 waiting deposits in %s", statistics, time.Since(started))
	if got := custodyEvaluation(t, f); got != "settled" {
		t.Fatalf("%s: the reading is %s, want settled", statistics, got)
	}
	// An index that leads with the network reads all of its events, whatever the transaction.
	wide := []string{"uq_chain_events_blockchain_key", "idx_chain_events_tx_id"}
	for _, statement := range *statements {
		if !strings.Contains(statement, "late_work_transactions") {
			continue
		}
		for _, node := range testutil.PlanNodes(t, f.db, statement) {
			if slices.Contains(wide, node.IndexName) || node.RelationName == "chain_events" && node.NodeType == "Seq Scan" {
				t.Fatalf("%s: an evaluation reads the network's events (%s %s):\n%s", statistics, node.NodeType,
					node.IndexName, statement)
			}
		}
	}
}

// Attacker-sized: 20,000 deposits posted to the ledger, the confirmation worker done with them, on statistics from
// before them. A reading reads only the blocks since the one it holds, and the evaluation and the treasury page only
// the treasury's own postings: each read every deposit's effect, event or posting before.
func TestTheCustodyReadsPassOverTheDepositHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 20,000 deposits")
	}
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 100, nil)
	reading := treasurycustody.Reading{
		BlockchainID: f.networkID, ChainAssetID: f.native, Position: 90, BlockHash: tronFamily.hash(90),
		Source: treasurycustody.SourceNode, TreasuryBalance: "5",
	}
	if err := Record(context.Background(), f.db, reading); err != nil {
		t.Fatal(err)
	}
	f.waitingDeposits(t, 20_000, "confirmed")
	testutil.MustExec(t, f.db, `
		WITH account AS (
		    INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), ?, ?)
		    RETURNING id)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, chain_effect_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'credit', effect.amount,
		       'chain_effect', 'chain_effect', effect.id, 'custody-scale-test', now()
		  FROM account, chain_effects AS effect WHERE effect.blockchain_id = ? AND effect.effect_key = 'waiting:0'`,
		f.networkID, f.native, f.networkID)
	testutil.MustExec(t, f.db, `DELETE FROM late_work_transactions WHERE blockchain_id = ?`, f.networkID)

	// Rows each read took from tables the deposits fill, in a transaction of its own.
	read := func(name string, tables []string, run func(tx *gorm.DB) error) {
		t.Helper()
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, tables...)
			if err := run(tx); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if rows := testutil.RowsRead(t, tx, tables...) - before; rows > 1_000 {
				t.Errorf("%s read %d rows of the 20,000 deposits' %v", name, rows, tables)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	history := []string{"chain_events", "chain_effects", "ledger_postings"}
	reading.Position, reading.BlockHash = 100, tronFamily.hash(100)
	read("a reading", history, func(tx *gorm.DB) error { return Record(context.Background(), tx, reading) })
	read("the evaluation", history, func(tx *gorm.DB) error {
		return treasurycustody.EvaluateDue(context.Background(), tx, f.networkID, confirmationworker.PostingPaths(), 6)
	})
	// Its deposits figure sums what our deposit addresses received, so the page reads their effects.
	var deposits string
	read("the treasury page", []string{"ledger_postings"}, func(tx *gorm.DB) error {
		networks, err := treasurycustody.Overview(context.Background(), tx, nil)
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == f.native && asset.Custody != nil {
					deposits = asset.Custody.Deposits
				}
			}
		}
		return err
	})
	if deposits != "0.02" {
		t.Errorf("the page's deposits = %q, want 0.02", deposits)
	}
	if got := custodyEvaluation(t, f); got != "settled" {
		t.Fatalf("the reading is %s, want settled", got)
	}
}

// Attacker-sized: 20,000 confirmed deposits to 10,000 addresses of ours, on statistics that saw the addresses and not
// the deposits. The page's deposits figure reads each address's effects by index and each effect's event by key, per
// asset; a join that read every address of ours per deposit would read 200,000,000 rows.
func TestTheTreasuryPageReadsEachDepositOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 20,000 deposits")
	}
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 100, nil)
	if err := Record(context.Background(), f.db, treasurycustody.Reading{
		BlockchainID: f.networkID, ChainAssetID: f.native, Position: 90, BlockHash: tronFamily.hash(90),
		Source: treasurycustody.SourceNode, TreasuryBalance: "5",
	}); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT gen_random_uuid(), 'TOurs' || lpad(i::text, 29, '0'), meta.id, i + 1, 'm/44h/195h/0h/0/' || (i + 1),
		       now(), now()
		  FROM wallet_meta AS meta, generate_series(1, 10000) AS i WHERE meta.blockchain_id = ?`, f.networkID)
	testutil.MustExec(t, f.db, `ANALYZE`)
	testutil.MustExec(t, f.db, `
		WITH paid AS (
		    INSERT INTO chain_transactions (
		        id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
		        succeeded, effective_policy_id, effective_policy_version,
		        required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
		        progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag, created_at,
		        updated_at)
		    SELECT md5('paid' || i)::uuid, block.blockchain_id, 'd' || lpad(to_hex(i), 63, '0'), block.id,
		           block.position, block.block_hash, 'confirmed', true, ?, ?, ?, ?, 0, 100, now(), now(), false,
		           0, now(), now()
		      FROM generate_series(1, 20000) AS i
		      JOIN chain_blocks AS block ON block.blockchain_id = ? AND block.position = 1 + i % 89
		       AND block.status = 'canonical'
		    RETURNING id, blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash, tx_hash),
		     events AS (
		    INSERT INTO chain_events (
		        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
		        event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		    SELECT md5('paid-event' || paid.id)::uuid, paid.blockchain_id, paid.inclusion_block_id,
		           paid.inclusion_position, paid.inclusion_block_hash, paid.id, 'paid:' || paid.tx_hash, paid.tx_hash,
		           'custody_fixture_transfer', 'node', 'canonical', 'confirmed', 1, now()
		      FROM paid
		    RETURNING id, blockchain_id, tx_id)
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), events.blockchain_id, events.id, 'paid:0', 0, ?,
		       'TOurs' || lpad((1 + ('x' || substr(events.tx_id, 57))::bit(32)::int % 10000)::text, 29, '0'),
		       0.000001, '0.000001', 'balance_delta'
		  FROM events`, f.policyID, f.policyVersion, f.required, f.required, f.networkID, f.native)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var deposits string
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "wallets", "chain_events")
		networks, err := treasurycustody.Overview(ctx, tx, nil)
		if err != nil {
			return err
		}
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == f.native && asset.Custody != nil {
					deposits = asset.Custody.Deposits
				}
			}
		}
		rows := testutil.RowsRead(t, tx, "wallets", "chain_events") - before
		t.Logf("the page read %d rows of our 10,002 addresses and the 20,000 deposits' events", rows)
		if rows > 100_000 {
			t.Errorf("the page read %d rows of our addresses and the deposits' events, want each about once", rows)
		}
		return nil
	}); err != nil {
		t.Fatalf("the treasury page: %v", err)
	}
	if deposits != "0.02" {
		t.Errorf("the page's deposits = %q, want 0.02", deposits)
	}
}

// 10,000 deposit addresses of ours, and 2,000 movements of strangers' TRX in the blocks since the held reading, on
// statistics from before them. Nothing of ours moved, so the reading keeps its position, and it asks our addresses
// about each movement by key: joined through the family's spelling, it read every address of ours per movement.
func TestAReadingAsksOurAddressesAboutEachMovementByKey(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 100, nil)
	reading := treasurycustody.Reading{
		BlockchainID: f.networkID, ChainAssetID: f.native, Position: 90, BlockHash: tronFamily.hash(90),
		Source: treasurycustody.SourceNode, TreasuryBalance: "5",
	}
	if err := Record(context.Background(), f.db, reading); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `ANALYZE`)
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT gen_random_uuid(), 'TOurs' || lpad(i::text, 29, '0'), meta.id, i + 1, 'm/44h/195h/0h/0/' || (i + 1),
		       now(), now()
		  FROM wallet_meta AS meta, generate_series(1, 10000) AS i WHERE meta.blockchain_id = ?`, f.networkID)
	testutil.MustExec(t, f.db, `
		WITH moved AS (
		    INSERT INTO chain_transactions (
		        id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
		        succeeded, effective_policy_id, effective_policy_version,
		        required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
		        progress_percent, confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at)
		    SELECT md5('stranger' || i)::uuid, block.blockchain_id, 'e' || lpad(to_hex(i), 63, '0'), block.id,
		           block.position, block.block_hash, 'detected', true, ?, ?, ?, 0, ?, 0, now(), false, 0,
		           now(), now()
		      FROM generate_series(1, 2000) AS i
		      JOIN chain_blocks AS block ON block.blockchain_id = ? AND block.position = 91 + i % 10
		       AND block.status = 'canonical'
		    RETURNING id, blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash, tx_hash),
		     events AS (
		    INSERT INTO chain_events (
		        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
		        event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		    SELECT md5('stranger-event' || moved.id)::uuid, moved.blockchain_id, moved.inclusion_block_id,
		           moved.inclusion_position, moved.inclusion_block_hash, moved.id, 'stranger:' || moved.tx_hash,
		           moved.tx_hash, 'custody_fixture_transfer', 'node', 'canonical', 'provisional', 1, now()
		      FROM moved
		    RETURNING id, blockchain_id, tx_id)
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), events.blockchain_id, events.id, 'stranger:0', 0, ?,
		       'TStranger' || substr(events.tx_id, 40), 1, '1', 'balance_delta'
		  FROM events`, f.policyID, f.policyVersion, f.required, f.required, f.networkID, f.native)

	reading.Position, reading.BlockHash = 100, tronFamily.hash(100)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "wallets")
		if err := Record(context.Background(), tx, reading); err != nil {
			return err
		}
		if rows := testutil.RowsRead(t, tx, "wallets") - before; rows > 2_000 {
			t.Errorf("the reading read %d rows of our 10,001 addresses about 2,000 movements", rows)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 90, tronFamily.hash(90), "5")
}

func custodyEvaluation(t *testing.T, f *fixture) string {
	t.Helper()
	var state string
	if err := f.db.Raw(`
		SELECT CASE WHEN evaluated_at IS NULL THEN 'not evaluated' ELSE COALESCE(unsettled_reason, 'settled') END
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`, f.networkID, f.native).
		Row().Scan(&state); err != nil {
		t.Fatalf("read the evaluation: %v", err)
	}
	return state
}
