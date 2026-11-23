package schemaupgrade

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The Payouts list (custom/payoutList.ts) asks AdminForth's list for one page and its count under each filter, search
// and sort it sends; these are the statements its Postgres connector writes for them. Over 200,000 payouts, 1% still
// queued, as the console's role on statistics from before the payouts and on fresh ones: each answers inside the
// console's 60 s wait, and on fresh statistics the default page and a day's window read by index, never the table.
func TestThePayoutsListAnswersEveryFilterSearchAndSortAtScale(t *testing.T) {
	testutil.Budget(t)
	t.Cleanup(startPostgres(t))
	const payouts = 200000
	f := seedLiveFixture(t)
	seed := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'TConsoLiveTestPayoutDestination123', 'normal', 'queued',
		          clock_timestamp(), 'console-scale-seed', clock_timestamp(), clock_timestamp())`, seed, f.blockchainID, f.assetID)
	// Statistics from before the payouts, kept there: autovacuum is off for the table the list reads.
	mustExec(t, f.db, `ANALYZE withdrawals`)
	mustExec(t, f.db, `ALTER TABLE withdrawals SET (autovacuum_enabled = false)`)
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, external_id, created_at, updated_at
		) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, allowlist_revision, source, g % 997 + 1, (g % 997 + 1)::text,
		         destination_type, 'TScaleDestination' || lpad(g::text, 17, '0'), fee_policy, 'queued', clock_timestamp(),
		         'console-scale-test', 'refund-' || g, clock_timestamp() - make_interval(mins => g),
		         clock_timestamp() - make_interval(mins => g)
		    FROM withdrawals, generate_series(1, ?) AS g WHERE id = ?`, payouts, seed)
	// Most payouts are long done: an operator failed every one but each hundredth, which still waits.
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a scale test',
		       failure_retryable = FALSE, next_attempt_at = NULL, completed_at = created_at + interval '1 minute',
		       updated_at = clock_timestamp()
		 WHERE requested_by = 'console-scale-test' AND substr(external_id, 8)::int % 100 <> 0`)

	day := time.Now().UTC().AddDate(0, 0, -30).Truncate(24 * time.Hour)
	page := func(where, order string) string {
		return `SELECT * FROM "withdrawals" ` + where + ` ORDER BY ` + order + ` LIMIT 10 OFFSET 0`
	}
	count := func(where string) string { return `SELECT COUNT(*) FROM "withdrawals" ` + where }
	search := `WHERE ("external_id" ILIKE ? OR cast("id" as text) ILIKE ? OR "destination_address" ILIKE ?)`
	type shape struct {
		name, sql string
		args      []any
		rows      int
		// The most rows of the table it may read; 0 is no bound.
		reads int64
	}
	newest := `"created_at" desc, "id" desc`
	shapes := []shape{
		{"the first page", page("", newest), nil, 10, 100},
		{"its count", count(""), nil, 1, 0},
		{"queued, newest first", page(`WHERE "status" = ?`, newest), []any{"queued"}, 10, 0},
		{"queued, counted", count(`WHERE "status" = ?`), []any{"queued"}, 1, 0},
		{"a status none has", page(`WHERE "status" = ?`, newest), []any{"confirmed"}, 0, 0},
		{"a network's", page(`WHERE "blockchain_id" = ?`, newest), []any{f.blockchainID}, 10, 0},
		{"a network's, counted", count(`WHERE "blockchain_id" = ?`), []any{f.blockchainID}, 1, 0},
		{"a day's window", page(`WHERE "created_at" >= ? AND "created_at" < ?`, newest), []any{day, day.AddDate(0, 0, 1)}, 10, 2000},
		{"a day's window, counted", count(`WHERE "created_at" >= ? AND "created_at" < ?`), []any{day, day.AddDate(0, 0, 1)}, 1, 2000},
		{"a reference searched", page(search, newest), []any{"%refund-199999%", "%refund-199999%", "%refund-199999%"}, 1, 0},
		{"a search, counted", count(search), []any{"%refund-199999%", "%refund-199999%", "%refund-199999%"}, 1, 0},
		{"an id searched", page(search, newest), []any{"%" + seed.String()[:8] + "%", "%" + seed.String()[:8] + "%", "%" + seed.String()[:8] + "%"}, -1, 0},
	}
	for _, sort := range []string{"external_id", "blockchain_id", "destination_address", "status", "amount", "created_at"} {
		for _, direction := range []string{"asc", "desc"} {
			order := `"` + sort + `" ` + direction + `, "id" ` + direction
			shapes = append(shapes, shape{"sorted by " + sort + " " + direction, page("", order), nil, 10, 0})
		}
	}

	for _, statistics := range []string{"before the payouts", "fresh"} {
		if statistics == "fresh" {
			mustExec(t, f.db, `VACUUM ANALYZE withdrawals`)
		}
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			for _, read := range shapes {
				started := time.Now()
				var got int
				var reads int64
				err := console.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SET LOCAL statement_timeout = '60s'`).Error; err != nil {
						return err
					}
					// As the console's sessions run (admin-app runtimeAdmission.ts withoutJit).
					if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
						return err
					}
					before := tableReads(t, tx, "withdrawals")
					rows, err := tx.Raw(read.sql, read.args...).Rows()
					if err != nil {
						return err
					}
					for rows.Next() {
						got++
					}
					if err := rows.Close(); err != nil {
						return err
					}
					reads = tableReads(t, tx, "withdrawals") - before
					return nil
				})
				t.Logf("statistics %s: %s took %s, %d rows, reading %d payouts", statistics, read.name,
					time.Since(started).Round(time.Millisecond), got, reads)
				switch {
				case err != nil:
					t.Errorf("statistics %s: %s: %v", statistics, read.name, err)
				case read.rows >= 0 && got != read.rows:
					t.Errorf("statistics %s: %s answered %d rows, want %d", statistics, read.name, got, read.rows)
				// Statistics of a near-empty table plan a whole-table scan, which still answers inside the wait.
				case statistics == "fresh" && read.reads > 0 && reads > read.reads:
					t.Errorf("statistics %s: %s read %d payouts, past the %d an index walk reads", statistics, read.name, reads, read.reads)
				}
			}
		})
	}
}
