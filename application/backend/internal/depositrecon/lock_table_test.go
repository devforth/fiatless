package depositrecon

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A transaction following 2500 wallets holds at most raiseChunk of their keys. A follow of exactly raiseChunk takes
// each wallet's, the next locks the incidents table instead; once the table is held, a follow takes no wallet's key
// beside it. Every incident is counted as before.
func TestAFollowPastTheChunkLocksTheTableNotEachWallet(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	f.addQuietWallets(t, 2499)
	testutil.MustExec(t, f.db, `ANALYZE`)
	_, eventID := f.transactionIn(t, f.db, 12, true)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), ?, ?, 'dust:' || paid.n, paid.n, ?, lower(paid.address), 0.000001, '1',
		         'balance_delta'
		    FROM (SELECT address, row_number() OVER (ORDER BY id) AS n FROM deposit_wallets
		           WHERE blockchain_id = ?) AS paid`, f.network, eventID, f.native, f.network)
	var pairs []Pair
	if err := f.db.Raw(`SELECT id AS deposit_wallet_id, ?::uuid AS chain_asset_id FROM deposit_wallets
	                     WHERE blockchain_id = ? ORDER BY id`, f.native, f.network).Scan(&pairs).Error; err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 2500 {
		t.Fatalf("premise: %d wallets, want 2500", len(pairs))
	}
	held := func(tx *gorm.DB) (keys int64, table bool) {
		t.Helper()
		if err := tx.Raw(`
			SELECT count(*) FILTER (WHERE locktype = 'advisory'),
			       COALESCE(bool_or(locktype = 'relation' AND mode = 'ExclusiveLock'), false)
			  FROM pg_locks
			 WHERE pid = pg_backend_pid()
			   AND (locktype = 'advisory' OR relation = 'unrequested_arrival_incidents'::regclass)`).
			Row().Scan(&keys, &table); err != nil {
			t.Fatal(err)
		}
		return keys, table
	}
	type step struct {
		pairs []Pair
		keys  int64
		table bool
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, steps := range [][]step{
			{{pairs[:raiseChunk], raiseChunk, false}, {pairs[raiseChunk : raiseChunk+1], raiseChunk, true}},
			{{pairs[raiseChunk+1 : 2400], 0, true}, {pairs[2400:], 0, true}},
		} {
			if err := runtime.Transaction(func(tx *gorm.DB) error {
				for _, step := range steps {
					if err := FollowArrivals(tx, step.pairs...); err != nil {
						return err
					}
					if keys, table := held(tx); keys != step.keys || table != step.table {
						t.Errorf("after following %d more wallets the transaction holds %d wallet keys and the "+
							"table %t, want %d and %t", len(step.pairs), keys, table, step.keys, step.table)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("follow: %v", err)
			}
		}
	})
	var opened struct {
		Count int64
		Total string
	}
	if err := f.db.Raw(`SELECT count(*) AS count, trim_scale(sum(amount))::text AS total
		FROM unrequested_arrival_incidents WHERE status = 'open' AND chain_asset_id = ?`, f.native).
		Scan(&opened).Error; err != nil {
		t.Fatal(err)
	}
	if opened.Count != 2500 || opened.Total != "0.0025" {
		t.Fatalf("the follows opened %+v, want 2500 incidents holding 0.000001 each", opened)
	}
}
