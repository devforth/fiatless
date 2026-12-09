package solanaoutbound

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// PAYOUT-FEE-ESTIMATE: the lane's fixed fee, and for a token the rent of the associated account the payout opens
// when the destination has none, as the node answers it. A rent the node does not answer is no figure, never zero.
func TestASolanaPayoutFeeIsItsFixedFeeAndTheRentOfAnAccountItOpens(t *testing.T) {
	t.Parallel()
	network, owner := uuid.New(), "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
	quote := func(node *treasuryNode, standard models.AssetStandard) (*big.Int, error) {
		worker := &Worker{node: node, config: WorkerConfig{NetworkIDs: []uuid.UUID{network}, FeeLamports: 5_000}}
		return worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{
			NetworkID: network, Standard: standard, Destination: owner, Amount: big.NewInt(1),
			Identity: json.RawMessage(`{"mint":"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"}`),
		})
	}
	for name, test := range map[string]struct {
		node     *treasuryNode
		standard models.AssetStandard
		want     int64
	}{
		"native SOL":                     {&treasuryNode{rent: 2_039_280}, models.AssetStandardNative, 5_000},
		"a token to an open account":     {&treasuryNode{}, models.AssetStandardSolanaSPL, 5_000},
		"a token whose account it opens": {&treasuryNode{rent: 2_039_280}, models.AssetStandardSolanaSPL, 5_000 + 2_039_280},
		"a Token-2022 account it opens":  {&treasuryNode{rent: 2_074_080}, models.AssetStandardSolanaToken2022, 5_000 + 2_074_080},
	} {
		if fee, err := quote(test.node, test.standard); err != nil || fee.Cmp(big.NewInt(test.want)) != 0 {
			t.Fatalf("%s: the fee = %v, %v; want %d lamports", name, fee, err, test.want)
		}
	}
	if fee, err := quote(&treasuryNode{rentErr: errors.New("node down")}, models.AssetStandardSolanaSPL); err == nil ||
		fee != nil {
		t.Fatalf("an unanswered rent = %v, %v; want no figure", fee, err)
	}
}
