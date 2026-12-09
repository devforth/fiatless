package treasurycustody

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The treasury page's deposits at a reading two blocks behind the chain: 50,000 transfers above it to 10,000 of our
// addresses, on statistics from before them, each address found in ours by its index. Joined to ours, the page
// scanned every address of ours once per transfer when stale statistics chose a nested loop: 43 s at 51,000 transfers
// above a reading, 0.1 s at the tip. Hash and merge joins are off here, as such statistics may leave them, so only
// reads by key keep the page inside its wait.
func TestTheTreasuryPageFindsWhatMovedAboveItsReadingByIndex(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TPageScaleTreasury000000000000001",
		[]string{"TPageScaleDeposit0000000000000001"}, "TPageScaleStranger00000000000001", 11)
	db := n.db
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT gen_random_uuid(), 'TPageScaleMany' || lpad(i::text, 20, '0'), meta.id, i + 10, 'm/0/' || (i + 10),
		       now(), now()
		  FROM wallet_meta AS meta, generate_series(1, 10000) AS i WHERE meta.blockchain_id = ?`, n.network)
	testutil.MustExec(t, db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects", "wallets"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (md5('page-scale')::uuid, ?, ?, ?, 40, ?, 'confirmed', true, ?, ?, 1, 1, 0, 100, 40, now(), now(),
		        false)`, n.network, n.hash(4000), n.blocks[40], n.hash(40), n.policyID, n.policyVersion)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		SELECT md5('page-scale' || i)::uuid, ?, 40, ?, md5('page-scale')::uuid, 'page-scale:' || i, ?, 'transfer',
		       'indexer', 'canonical', 'confirmed', 1, now()
		  FROM generate_series(1, 50) AS i`, n.network, n.hash(40), n.hash(4000))
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, md5('page-scale' || (1 + (i - 1) / 1000))::uuid, 'page-scale:' || i,
		       (i - 1) % 1000, ?, 'TPageScaleMany' || lpad((1 + i % 10000)::text, 20, '0'), 0.000001, '1', 'balance_delta'
		  FROM generate_series(1, 50000) AS i`, n.network, n.native)
	if err := Record(context.Background(), db, Reading{
		BlockchainID: n.network, ChainAssetID: n.native, Position: 38, Source: SourceNode, TreasuryBalance: "1",
	}); err != nil {
		t.Fatal(err)
	}
	var rows []overviewRow
	started := time.Now()
	if err := db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `SET LOCAL jit = off`)
		testutil.MustExec(t, tx, `SET LOCAL enable_hashjoin = off`)
		testutil.MustExec(t, tx, `SET LOCAL enable_mergejoin = off`)
		testutil.MustExec(t, tx, `SET LOCAL statement_timeout = '20s'`)
		return tx.Raw(overviewSQL).Scan(&rows).Error
	}); err != nil {
		t.Fatalf("the treasury page with 50,000 transfers above its reading: %v", err)
	}
	t.Logf("the treasury page read in %s", time.Since(started).Round(time.Millisecond))
	found := false
	for _, row := range rows {
		if row.NetworkID == n.network && row.AssetID == n.native {
			found = true
			// Every transfer is above the reading: our addresses held nothing at it.
			if trimmed(row.Deposits) != "0" {
				t.Fatalf("the page's deposits at the reading are %s, want 0", row.Deposits)
			}
			// And what they moved since, which the page shows as verifying.
			if trimmed(row.MovedAbove) != "0.05" {
				t.Fatalf("the page's movements above the reading are %s, want 0.05", row.MovedAbove)
			}
		}
	}
	if !found {
		t.Fatal("the page does not list the network's asset")
	}
}
