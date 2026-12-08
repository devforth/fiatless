package testutil

import (
	"fmt"
	"math"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A pool logged in as role whose clock_timestamp() runs offset from this host's clock, as when the
// database and the application host disagree. CURRENT_TIMESTAMP and column defaults are not shifted, and neither is a
// schema function: each pins its search_path with pg_catalog first, so the shift reaches the SQL the application sends.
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
	// A shadow the session's search_path no longer finds would leave every clock test comparing one clock with itself.
	var shift float64
	if err := skewed.Raw(`SELECT extract(epoch FROM clock_timestamp() - pg_catalog.clock_timestamp())`).
		Scan(&shift).Error; err != nil || math.Abs(shift-offset.Seconds()) > 5 {
		t.Fatalf("the skewed pool's clock is %.1fs off, want %.1fs: %v", shift, offset.Seconds(), err)
	}
	return skewed
}
