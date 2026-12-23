package testutil

import (
	"testing"

	"gorm.io/gorm"
)

// This package has no TestMain: a server for one test, and a database on it.
func ownDB(t *testing.T) *gorm.DB {
	t.Helper()
	NeedsPostgres(t)
	cleanup, err := StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	// First, so it runs after the database's own cleanup.
	t.Cleanup(cleanup)
	return NewPostgresDB(t)
}

// Statistics are the test's alone: autovacuum would analyze a slow test's rows behind its back, and a plan that only
// fresh statistics rescue would pass.
func TestOnlyATestAnalyzesItsDatabase(t *testing.T) {
	db := ownDB(t)
	var tables, visited int64
	if err := db.Raw(`
		SELECT count(*), count(*) FILTER (WHERE NOT COALESCE(reloptions @> ARRAY['autovacuum_enabled=false'], false))
		  FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`).
		Row().Scan(&tables, &visited); err != nil {
		t.Fatal(err)
	}
	if tables == 0 || visited != 0 {
		t.Fatalf("autovacuum visits %d of the test database's %d tables, want none of them", visited, tables)
	}
}

// A whole index read without its table counts as read: table rows alone stay at zero, and so would a bound on them.
func TestRowsReadCountsAnIndexReadWithoutItsTable(t *testing.T) {
	const rows = 1000
	db := ownDB(t)
	MustExec(t, db, `CREATE TABLE read_probe (id bigint PRIMARY KEY) WITH (autovacuum_enabled = false)`)
	MustExec(t, db, `INSERT INTO read_probe SELECT generate_series(1, ?)`, rows)
	// Every page all-visible, so the scan asks the table for none of them.
	MustExec(t, db, `VACUUM (ANALYZE) read_probe`)
	if err := db.Transaction(func(tx *gorm.DB) error {
		MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		fetched := func() (n int64) {
			if err := tx.Raw(`SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_xact_user_tables
			                   WHERE relname = 'read_probe'`).Row().Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		fetchedBefore, before := fetched(), RowsRead(t, tx, "read_probe")
		MustExec(t, tx, `SELECT count(id) FROM read_probe`)
		if got := RowsRead(t, tx, "read_probe") - before; got != rows {
			t.Errorf("an index-only scan of %d entries reads %d, want each", rows, got)
		}
		if got := fetched() - fetchedBefore; got != 0 {
			t.Errorf("the scan fetched %d table rows: not index-only, so the test proves nothing", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
