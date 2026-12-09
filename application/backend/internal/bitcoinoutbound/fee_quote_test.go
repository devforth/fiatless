package bitcoinoutbound

import (
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// PAYOUT-FEE-ESTIMATE: the node's estimatesmartfee rate, as this cycle's gate takes it, times the payout's size with
// one treasury coin and its change. A rate the node cannot give is no figure, never zero.
func TestABitcoinPayoutFeeIsTheNodesRateTimesItsSize(t *testing.T) {
	t.Parallel()
	network := uuid.New()
	worker := &Worker{fees: &stubFees{rate: 12}, config: WorkerConfig{NetworkIDs: []uuid.UUID{network}},
		inputVBytes: 58, changeVBytes: 43}
	fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: network, Amount: big.NewInt(1)})
	if err != nil || fee.Cmp(big.NewInt(12*(fixedVBytes+58+43))) != 0 {
		t.Fatalf("the fee = %v, %v; want 12 sat/vB over %d vB", fee, err, fixedVBytes+58+43)
	}
	worker.fees = &stubFees{err: errors.New("no estimate")}
	if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: network}); err == nil ||
		fee != nil {
		t.Fatalf("without a rate the fee = %v, %v; want no figure", fee, err)
	}
	if fee, err := worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: uuid.New()}); err == nil ||
		fee != nil {
		t.Fatalf("a network no lane runs = %v, %v; want no figure", fee, err)
	}
}
