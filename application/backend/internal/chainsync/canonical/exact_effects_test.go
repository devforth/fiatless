package canonical

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
)

// An asset's decimals past 255 are refused: 2^32+6 would wrap to 6 and pass a raw amount scaled by 6.
func TestEffectDecimalsOutsideTheirRangeAreRefused(t *testing.T) {
	asset := uuid.New()
	amount, err := ledger.ParseExactAmount("0.000001")
	if err != nil {
		t.Fatal(err)
	}
	transactions := []Transaction{{Events: []Event{{Effects: []Effect{
		{EffectKey: "effect", ChainAssetID: asset, RawAmount: "1", Amount: amount},
	}}}}}
	for decimals, want := range map[int]error{6: nil, -1: ErrInvalidBatch, 256: ErrInvalidBatch, 1<<32 + 6: ErrInvalidBatch} {
		specs := map[uuid.UUID]assetSpec{asset: {ID: asset, AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals}}
		if err := validateExactEffects(transactions, specs); !errors.Is(err, want) {
			t.Errorf("%d decimals: %v, want %v", decimals, err, want)
		}
	}
}
