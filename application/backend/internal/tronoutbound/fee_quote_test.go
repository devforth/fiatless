package tronoutbound

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// A TRX payout pays its bytes' bandwidth at today's price, a TRC-20 one also the energy its
// simulation from the treasury uses, as simulateTokenTransfer runs it. No answer is no figure, never zero.
func TestATronPayoutFeeIsItsBandwidthAndItsSimulatedEnergy(t *testing.T) {
	t.Parallel()
	const destination = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	network := uuid.New()
	quote := func(node *treasuryNode, standard models.AssetStandard, identity string) (*big.Int, error) {
		worker := &Worker{node: node, signer: stubSigner{}, config: WorkerConfig{NetworkIDs: []uuid.UUID{network}}}
		return worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{
			NetworkID: network, Standard: standard, Identity: json.RawMessage(identity),
			Destination: destination, Amount: big.NewInt(7_500_000),
		})
	}
	// stubPrices: 1,000 sun a byte, 100 sun an energy unit.
	if fee, err := quote(&treasuryNode{}, models.AssetStandardNative, `{"kind":"native"}`); err != nil ||
		fee.Cmp(big.NewInt(NativeTransferBandwidthBytes*1_000)) != 0 {
		t.Fatalf("a TRX payout's fee = %v, %v; want its 320 bytes of bandwidth", fee, err)
	}
	node := &treasuryNode{energy: func(string) Energy { return Energy{Used: 13_045} }}
	fee, err := quote(node, models.AssetStandardTronTRC20, `{"contract_address":"TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"}`)
	if err != nil || fee.Cmp(big.NewInt(13_045*100+TRC20TransferBandwidthBytes*1_000)) != 0 {
		t.Fatalf("a TRC-20 payout's fee = %v, %v; want 13045 energy and 400 bytes", fee, err)
	}
	if node.simulations != 1 || len(node.recipients) != 1 || node.recipients[0] != destination {
		t.Fatalf("the node simulated %d transfers to %v, want one to the destination", node.simulations, node.recipients)
	}
	for name, failing := range map[string]*treasuryNode{
		"refused":       {simulate: func(string) error { return ErrTransferRefused }},
		"prices unread": {pricesErr: errors.New("node down")},
	} {
		if fee, err := quote(failing, models.AssetStandardTronTRC20, `{"contract_address":"TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"}`); err == nil || fee != nil {
			t.Fatalf("%s: the fee = %v, %v; want no figure", name, fee, err)
		}
	}
	if fee, err := (&Worker{}).EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: network}); err == nil ||
		fee != nil {
		t.Fatalf("a network no lane runs = %v, %v; want no figure", fee, err)
	}
}
