package schemarules

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The Payouts list (custom/lib/payoutList.ts) as AdminForth's Postgres connector asks it, the kind the resource's
// payoutsOnly hook ANDs last. Behind 3,000 payouts and under 500 newer internal moves, on fresh statistics, a page, a
// window of days and the sort by Reference read by index, never the table or past an internal move.
func TestThePayoutsListReadsByIndexPastEveryInternalMove(t *testing.T) {
	// Ten minutes apart: 144 a day.
	const payouts, moves, aDay = 3000, 500, 144
	f := seedLiveFixture(t)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, failure_code, failure_message, completed_at, requested_by, external_id, created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 1, 'address', 'TScaleDestination' || lpad(g::text, 17, '0'), 'normal', 'failed',
			       NULL, 'failed_by_operator', 'a list test', now(), 'console-list-test', 'refund-' || g,
			       now() - make_interval(mins => 10 * g), now() - make_interval(mins => 10 * g)
			  FROM generate_series(1, ?) AS g`, f.blockchainID, f.assetID, payouts)
		// Sweeps finish beside payouts and are never pruned: the newest rows, with no reference.
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic, amount,
				destination_type, destination_address, fee_policy, status, next_attempt_at, failure_code,
				failure_message, completed_at, requested_by, created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 'sweep', ?, ?, 1, 1, 'address', ?, 'normal', 'failed', NULL, 'sweep_stale',
			       'a list test', now(), 'console-list-test', now(), now()
			  FROM generate_series(1, ?)`, f.blockchainID, f.assetID, f.depositID, f.depositAddress, f.walletAddress, moves)
	})
	mustExec(t, f.db, `ANALYZE withdrawals`)

	day := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour)
	week := []any{time.Now().AddDate(0, 0, -7), "payout"}
	const newest = ` ORDER BY "created_at" desc, "id" desc LIMIT 10 OFFSET 0`
	const window = `FROM "withdrawals" WHERE "created_at" >= ? AND "created_at" < ? AND "kind" = ?`
	const ofStatus = `FROM "withdrawals" WHERE "status" = ? AND "blockchain_id" = ? AND "created_at" >= ? AND "created_at" < ? AND "kind" = ?`
	inWindow, inStatus := []any{day, day.AddDate(0, 0, 1), "payout"}, []any{"failed", f.blockchainID, day, day.AddDate(0, 0, 1), "payout"}
	for _, read := range []struct {
		name, sql string
		args      []any
		// The rows it answers, and the most rows and index entries of the table it may read.
		rows int
		most int64
	}{
		{"the first page", `SELECT * FROM "withdrawals" WHERE "kind" = ?` + newest, []any{"payout"}, 10, 40},
		{"the past seven days", `SELECT * FROM "withdrawals" WHERE "created_at" >= ? AND "kind" = ?` + newest, week, 10, 40},
		{"by Reference", `SELECT * FROM "withdrawals" WHERE "kind" = ? ORDER BY "external_id" asc, "id" asc LIMIT 10 OFFSET 0`,
			[]any{"payout"}, 10, 40},
		{"by Reference, descending", `SELECT * FROM "withdrawals" WHERE "kind" = ? ORDER BY "external_id" desc, "id" desc LIMIT 10 OFFSET 0`,
			[]any{"payout"}, 10, 40},
		{"a day's window", `SELECT * ` + window + newest, inWindow, 10, 3 * aDay},
		{"a day's window, counted", `SELECT COUNT(*) ` + window, inWindow, 1, 3 * aDay},
		{"a network's day of one status", `SELECT * ` + ofStatus + newest, inStatus, 10, 3 * aDay},
		{"a network's day of one status, counted", `SELECT COUNT(*) ` + ofStatus, inStatus, 1, 3 * aDay},
	} {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			if err := console.Transaction(func(tx *gorm.DB) error {
				before := testutil.RowsRead(t, tx, "withdrawals")
				var rows []map[string]any
				if err := tx.Raw(read.sql, read.args...).Scan(&rows).Error; err != nil {
					return err
				}
				if reads := testutil.RowsRead(t, tx, "withdrawals") - before; len(rows) != read.rows || reads > read.most {
					t.Errorf("%s answered %d rows reading %d payouts and index entries, want %d rows and at most %d reads", read.name,
						len(rows), reads, read.rows, read.most)
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", read.name, err)
			}
		})
	}
}
