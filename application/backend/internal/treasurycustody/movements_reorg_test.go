package treasurycustody

import (
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A reorg orphans a payment's two events, and a re-inclusion anchors them again one by one in an earlier block at an
// earlier time: after each statement each wallet's kept movement is what the console's views summed
// from the history, its latest block and time falling with its events as well as rising.
func TestAReorgMovesEachWalletMovementWithItsEvents(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TMovementsReorgTreasury0000000001",
		[]string{"TMovementsReorgDeposit00000000001"}, "TMovementsReorgStranger000000001", 1451)
	transaction, hash := uuid.New(), fmt.Sprintf("%064x", 0x4e0a9)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, 35, ?, 'confirmed', true, ?, ?, 1, 1, 0, 100, 35, now(), now(), false)`,
		transaction, n.network, hash, n.blocks[35], n.hash(35), n.policyID, n.policyVersion)
	events := []uuid.UUID{uuid.New(), uuid.New()}
	for index, event := range events {
		testutil.MustExec(t, n.db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
				status, finality, allowlist_revision, event_time)
			VALUES (?, ?, 35, ?, ?, ?, ?, 'transfer', 'indexer', 'canonical', 'confirmed', 1,
			        timestamptz '2026-11-17 12:00:00+00' + make_interval(mins => ?))`,
			event, n.network, n.hash(35), transaction, fmt.Sprintf("reorg:%d", index), hash, index)
	}
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES (gen_random_uuid(), ?, ?, 'reorg:0', 0, ?, ?, 5, '5', 'balance_delta'),
		       (gen_random_uuid(), ?, ?, 'reorg:1', 1, ?, ?, -5, '-5', 'balance_delta'),
		       (gen_random_uuid(), ?, ?, 'reorg:0', 0, ?, ?, 2.5, '2.5', 'balance_delta')`,
		n.network, events[0], n.native, n.ours[0], n.network, events[0], n.native, n.mainWallet,
		n.network, events[1], n.native, n.ours[0])

	kept := func(step, address, want string) {
		t.Helper()
		var rows []string
		if err := n.db.Raw(`
			SELECT kept.amount::text || ' ' || to_char(kept.event_time AT TIME ZONE 'UTC', 'HH24:MI') || ' ' ||
			       kept.block_position::text || ' ' || movement.wallet_amount::text
			  FROM wallet_movements AS kept
			  JOIN wallets AS ours ON ours.id = kept.wallet_id
			  JOIN wallet_transactions AS movement
			    ON movement.wallet_id = kept.wallet_id AND movement.chain_asset_id = kept.chain_asset_id
			   AND movement.chain_transaction_id = kept.chain_transaction_id
			 WHERE ours.address = ? AND kept.chain_transaction_id = ?`, address, transaction).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0] != want {
			t.Fatalf("%s: %s keeps %v (amount, latest time, latest block, the view's amount), want [%s]", step, address,
				rows, want)
		}
		var drifted []map[string]any
		if err := n.db.Raw(runbookSQL(t, "-- Movements whose kept row")).Scan(&drifted).Error; err != nil {
			t.Fatal(err)
		}
		if len(drifted) != 0 {
			t.Fatalf("%s: the runbook's movement check lists %v", step, drifted)
		}
	}
	kept("written", n.ours[0], "7.5 12:01 35 7.5")
	kept("written", n.mainWallet, "-5 12:00 35 -5")

	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		testutil.MustExec(t, runtime, `
			UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = now()
			 WHERE blockchain_id = ? AND block_position >= 30`, n.network)
		kept("orphaned by the reorg", n.ours[0], "0 12:01 35 0")
		kept("orphaned by the reorg", n.mainWallet, "0 12:00 35 0")

		testutil.MustExec(t, runtime, `
			UPDATE chain_events SET status = 'canonical', finality = 'confirmed', block_position = 25, block_hash = ?,
			       block_id = ?, event_time = event_time - interval '1 hour', updated_at = now()
			 WHERE id = ?`, n.hash(25), n.blocks[25], events[0])
		kept("the first event re-anchored earlier", n.ours[0], "5 12:01 35 5")
		kept("the first event re-anchored earlier", n.mainWallet, "-5 11:00 25 -5")

		testutil.MustExec(t, runtime, `
			UPDATE chain_events SET status = 'canonical', finality = 'confirmed', block_position = 25, block_hash = ?,
			       block_id = ?, event_time = event_time - interval '1 hour', updated_at = now()
			 WHERE id = ?`, n.hash(25), n.blocks[25], events[1])
		kept("both re-anchored earlier", n.ours[0], "7.5 11:01 25 7.5")

		late := uuid.New()
		testutil.MustExec(t, runtime, `
			INSERT INTO chain_events (
				id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
				status, finality, allowlist_revision, event_time)
			VALUES (?, ?, 20, ?, ?, 'reorg:late', ?, 'transfer', 'indexer', 'orphaned', 'provisional', 1,
			        timestamptz '2026-11-17 10:00:00+00')`, late, n.network, n.hash(20), transaction, hash)
		testutil.MustExec(t, runtime, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
			VALUES (gen_random_uuid(), ?, ?, 'reorg:late', 0, ?, ?, 1, '1', 'balance_delta')`,
			n.network, late, n.native, n.ours[0])
		kept("an orphan of an earlier block stored last", n.ours[0], "7.5 11:01 25 7.5")
	})
}
