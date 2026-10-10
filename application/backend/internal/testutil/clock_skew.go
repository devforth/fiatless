package testutil

import (
	"fmt"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A pool logged in as role whose clock_timestamp() runs offset from this host's clock, as when the
// database and the application host disagree. CURRENT_TIMESTAMP and column defaults are not shifted.
func SkewedClockDB(t *testing.T, db *gorm.DB, role string, offset time.Duration) *gorm.DB {
	t.Helper()
	MustExec(t, db, `CREATE SCHEMA IF NOT EXISTS test_clock_skew`)
	MustExec(t, db, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION test_clock_skew.clock_timestamp() RETURNS timestamptz
		LANGUAGE sql VOLATILE AS 'SELECT pg_catalog.clock_timestamp() + make_interval(secs => %f)'`,
		offset.Seconds()))
	MustExec(t, db, `GRANT USAGE ON SCHEMA test_clock_skew TO `+role)
	MustExec(t, db, `GRANT EXECUTE ON FUNCTION test_clock_skew.clock_timestamp() TO `+role)
	// Named after the shadow: a search_path that omits pg_catalog searches it first.
	skewed, err := gorm.Open(postgres.Open(
		PostgresRoleDSN(t, db, role)+" search_path=test_clock_skew,pg_catalog,public"), gormConfig())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := skewed.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return skewed
}
