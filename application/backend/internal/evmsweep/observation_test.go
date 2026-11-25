package evmsweep

import (
	"math/big"
	"reflect"
	"testing"

	"fiatless/internal/models"
)

// A wrong zero here silently skips a funded wallet, so every boundary is asserted.
func TestHeadBalanceIsConsistent(t *testing.T) {
	t.Parallel()
	n := func(i int64) *big.Int { return big.NewInt(i) }
	for _, tc := range []struct {
		name            string
		head, confirmed *big.Int
		want            bool
	}{
		{"head above confirmed is a later deposit", n(500), n(100), true},
		{"head equal to confirmed", n(100), n(100), true},
		{"head below confirmed cannot happen under the address lane mutex", n(99), n(100), false},
		{"negative head", n(-1), n(0), false},
		{"negative confirmed", n(0), n(-1), false},
		{"nil head", nil, n(0), false},
		{"nil confirmed", n(0), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := headBalanceIsConsistent(tc.head, tc.confirmed); got != tc.want {
				t.Fatalf("headBalanceIsConsistent(%v, %v) = %v, want %v",
					tc.head, tc.confirmed, got, tc.want)
			}
		})
	}
}

// A new column must join sameNativeBalanceObservation or be excluded here, or a replay ignores it.
func TestSameNativeBalanceObservationCoversEveryColumn(t *testing.T) {
	t.Parallel()
	if fields := reflect.TypeOf(models.EVMSweepBalanceObservation{}).NumField(); fields != 16 {
		t.Fatalf("EVMSweepBalanceObservation has %d fields; sameNativeBalanceObservation covers 16", fields)
	}
}
