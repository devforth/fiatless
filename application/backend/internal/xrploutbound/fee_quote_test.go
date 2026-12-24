package xrploutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// Every XRPL payout signs the lane's fixed fee in drops.
func TestAnXRPLPayoutFeeIsTheLanesFixedFee(t *testing.T) {
	t.Parallel()
	network := uuid.New()
	worker := &Worker{config: WorkerConfig{NetworkIDs: []uuid.UUID{network}, FeeDrops: 12}}
	if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{
		NetworkID: network, Standard: models.AssetStandardNative, Amount: new(big.Int),
	}); err != nil || fee.Cmp(big.NewInt(12)) != 0 {
		t.Fatalf("the fee = %v, %v; want 12 drops", fee, err)
	}
	if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: uuid.New()}); err == nil ||
		fee != nil {
		t.Fatalf("a network no lane runs = %v, %v; want no figure", fee, err)
	}
}
