package schemarules

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Tables whose blockchain_id no key holds: triggers copy the first four's rows from rows that a key holds, and a
// retired reference outlives its payout.
var networksHeldByNoKey = []string{"chain_address_balances", "late_work_transactions", "treasury_posted_balances",
	"wallet_movements", "retired_payout_references"}

// Few tables have a key to blockchains of their own: the others reach it through the key of a row they name. A key with
// a NULL column checks nothing, so only one whose columns are all NOT NULL counts.
func TestEveryNetworkColumnReachesBlockchainsThroughItsKeys(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var tables []struct {
		Name string
		Held bool
	}
	if err := db.Raw(`
		WITH RECURSIVE held(relid, network) AS (
			SELECT attrelid, attnum FROM pg_attribute
			 WHERE attrelid = 'public.blockchains'::regclass AND attname = 'id'
			UNION
			SELECT con.conrelid, key.child
			  FROM held
			  JOIN pg_constraint AS con ON con.contype = 'f' AND con.convalidated AND con.confrelid = held.relid
			 CROSS JOIN LATERAL unnest(con.conkey, con.confkey) AS key(child, parent)
			 WHERE key.parent = held.network
			   AND NOT EXISTS (SELECT 1 FROM pg_attribute AS a
			                    WHERE a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey) AND NOT a.attnotnull)
		)
		SELECT c.relname AS name,
		       EXISTS (SELECT 1 FROM held WHERE held.relid = c.oid AND held.network = a.attnum) AS held
		  FROM pg_class AS c
		  JOIN pg_attribute AS a ON a.attrelid = c.oid AND a.attname = 'blockchain_id' AND a.attnotnull
		 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
		 ORDER BY 1`).Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, table := range tables {
		if listed := slices.Contains(networksHeldByNoKey, table.Name); table.Held == listed {
			t.Errorf("%s: keys hold its blockchain_id: %t, listed as held by none: %t", table.Name, table.Held, listed)
		}
		if table.Held {
			held++
		}
	}
	if held < 50 {
		t.Fatalf("only %d tables with a held blockchain_id were found: the query is broken", held)
	}
}

// Beside the walk above, the rows themselves: each is taken on its own network and refused on an unknown one.
func TestARowOfAnUnknownNetworkIsRefusedByTheKeyOfARowItNames(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	transactionID := f.recordTransaction(t, f.db, "detected", tronHash())
	for name, insert := range map[string]func(tx *gorm.DB, network uuid.UUID) error{
		"withdrawals": func(tx *gorm.DB, network uuid.UUID) error {
			return tx.Exec(`
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
					fee_policy, status, next_attempt_at, requested_by, external_id)
				VALUES (gen_random_uuid(), ?, ?, 1, 'address', 'TImpliedKeysPayoutDestination12345', 'normal', 'queued',
					clock_timestamp(), 'implied-keys-test', gen_random_uuid()::text)`, network, f.assetID).Error
		},
		"chain_events": func(tx *gorm.DB, network uuid.UUID) error {
			return tx.Exec(`
				INSERT INTO chain_events (id, blockchain_id, event_key, tx_id, event_kind, source, status, finality,
					allowlist_revision)
				VALUES (gen_random_uuid(), ?, 'implied-keys', 'implied-keys', 'transfer', 'indexer', 'observed',
					'provisional', ?)`, network, f.revision).Error
		},
		"treasury_incidents": func(tx *gorm.DB, network uuid.UUID) error {
			return tx.Exec(`
				INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
				VALUES (?, ?, ?, ?, -1, 'outside_outflow')`, network, transactionID, f.walletID, f.assetID).Error
		},
	} {
		// Without the table's own guards: withdrawals_asset_amount_guard refuses an unknown network before the key does.
		testutil.WithTriggersDisabled(t, f.db, name, func(tx *gorm.DB) {
			testutil.RequireRefusal(t, tx.Transaction(func(tx *gorm.DB) error { return insert(tx, uuid.New()) }),
				"23503", "violates foreign key constraint", "a "+name+" row of an unknown network")
			if err := insert(tx, f.blockchainID); err != nil {
				t.Fatalf("control: the same %s row on its own network was refused: %v", name, err)
			}
		})
	}
}
