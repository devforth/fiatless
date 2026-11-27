package evmsweep

import (
	"reflect"
	"testing"

	"fiatless/internal/models"
)

// A new column must join sameNativeBalanceObservation or be excluded here, or a replay ignores it.
func TestSameNativeBalanceObservationCoversEveryColumn(t *testing.T) {
	t.Parallel()
	if fields := reflect.TypeOf(models.EVMSweepBalanceObservation{}).NumField(); fields != 16 {
		t.Fatalf("EVMSweepBalanceObservation has %d fields; sameNativeBalanceObservation covers 16", fields)
	}
}
