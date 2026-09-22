package dbclock

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Wall is clock_timestamp(); stamp anything a query compares to clock_timestamp() (leases, backoff) from here.
func Wall(db *gorm.DB) (time.Time, error) { return read(db, "SELECT clock_timestamp()") }

// Transaction is CURRENT_TIMESTAMP, frozen until commit; stamp rows read back with `<= CURRENT_TIMESTAMP` from here.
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
