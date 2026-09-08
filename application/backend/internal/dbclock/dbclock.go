// Package dbclock reads the PostgreSQL clock. It is a leaf (gorm and the
// standard library only) so any package that stamps a row can use it without
// an import cycle.
//
// PostgreSQL keeps two clocks and they are not interchangeable:
//
//   - Wall is clock_timestamp(): the instant of the read, which keeps moving
//     inside a transaction. A stamp that a query later compares against
//     clock_timestamp() (lease expiry, retry backoff, freshness windows) must
//     come from here, or a long transaction decides "now" in the past.
//   - Transaction is CURRENT_TIMESTAMP: the transaction's start, frozen until
//     commit. A row that consumers resolve with `column <= CURRENT_TIMESTAMP`
//     (activated_at on an allowlist revision or signer binding) must be
//     stamped from here, or a pre-commit load in the same transaction cannot
//     see what it just wrote.
//
// Both return UTC and never a zero time without an error.
package dbclock

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Wall returns clock_timestamp(): the wall clock at the moment of the read.
func Wall(db *gorm.DB) (time.Time, error) { return read(db, "SELECT clock_timestamp()") }

// Transaction returns CURRENT_TIMESTAMP: the start of the transaction db is
// in, or of the statement itself when db is not inside one.
func Transaction(db *gorm.DB) (time.Time, error) { return read(db, "SELECT CURRENT_TIMESTAMP") }

func read(db *gorm.DB, query string) (time.Time, error) {
	var now time.Time
	if err := db.Raw(query).Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	if now.IsZero() {
		return time.Time{}, errors.New("database returned zero time")
	}
	return now.UTC(), nil
}
