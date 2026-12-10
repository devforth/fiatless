package repositories

import (
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An asset's decimals past 255 are refused: 2^32+8 would wrap to 8 and take 1 as 10^8 atomic units.
func TestPayoutAmountDecimalsOutsideTheirRangeAreRefused(t *testing.T) {
	t.Parallel()
	amount := testutil.MustParseExactAmount("1")
	ceiling := new(big.Int).Lsh(big.NewInt(1), 256)
	for decimals, want := range map[int]error{8: nil, -1: ErrAmountPrecision, 256: ErrAmountPrecision, 1<<32 + 8: ErrAmountPrecision} {
		if err := validateAssetAmount(amount, ledger.AmountModelAtomicInteger, &decimals, ceiling); !errors.Is(err, want) {
			t.Errorf("%d decimals: %v, want %v", decimals, err, want)
		}
	}
}
