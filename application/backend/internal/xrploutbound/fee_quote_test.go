package xrploutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// PAYOUT-FEE-ESTIMATE: every XRPL payout signs the lane's fixed fee in drops, issued currency or XRP.
func TestAnXRPLPayoutFeeIsTheLanesFixedFee(t *testing.T) {
	t.Parallel()
	network := uuid.New()
	worker := &Worker{config: WorkerConfig{NetworkIDs: []uuid.UUID{network}, FeeDrops: 12}}
	for _, standard := range []models.AssetStandard{models.AssetStandardNative, models.AssetStandardXRPLIssued} {
		if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{
			NetworkID: network, Standard: standard, Amount: new(big.Int),
		}); err != nil || fee.Cmp(big.NewInt(12)) != 0 {
			t.Fatalf("%s: the fee = %v, %v; want 12 drops", standard, fee, err)
		}
	}
	if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: uuid.New()}); err == nil ||
		fee != nil {
		t.Fatalf("a network no lane runs = %v, %v; want no figure", fee, err)
	}
}
