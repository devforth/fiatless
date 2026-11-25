package evmsweep

import (
	"testing"
	"time"

	"fiatless/internal/testutil"
)

func TestADurationBindsAsAPostgresInterval(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	for _, window := range []time.Duration{
		time.Microsecond, 1500 * time.Millisecond, 90 * time.Second, 36 * time.Hour,
	} {
		var micros int64
		if err := db.Raw(`
			SELECT (EXTRACT(EPOCH FROM CAST(? AS INTERVAL)) * 1000000)::bigint
		`, window).Scan(&micros).Error; err != nil {
			t.Fatalf("bind %s as an interval: %v", window, err)
		}
		if micros != window.Microseconds() {
			t.Fatalf("%s bound as %d microseconds, want %d",
				window, micros, window.Microseconds())
		}
		var before bool
		if err := db.Raw(`
			SELECT clock_timestamp() - CAST(? AS INTERVAL) < clock_timestamp()
		`, window).Scan(&before).Error; err != nil || !before {
			t.Fatalf("clock_timestamp() - %s: before=%t err=%v", window, before, err)
		}
	}
}
