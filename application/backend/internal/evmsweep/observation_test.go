package evmsweep

import (
	"math/big"
	"reflect"
	"testing"

	"fiatless/internal/models"
)

// TestHeadBalanceIsConsistent covers the shared predicate that replaces three
// byte-identical per-chain copies (tronHeadBalanceIsConsistent,
// solanaHeadBalanceIsConsistent, xrplHeadBalanceIsConsistent). A wrong ZERO
// here silently skips a funded wallet, so each boundary is asserted rather
// than sampled.
func TestHeadBalanceIsConsistent(t *testing.T) {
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

// sameNativeBalanceObservation compares every one of the 16 observation
// columns. A new column must be added to the predicate or excluded on purpose
// here, or a replay silently ignores it.
func TestSameNativeBalanceObservationCoversEveryColumn(t *testing.T) {
	if fields := reflect.TypeOf(models.EVMSweepBalanceObservation{}).NumField(); fields != 16 {
		t.Fatalf("EVMSweepBalanceObservation has %d fields; sameNativeBalanceObservation covers 16", fields)
	}
}
