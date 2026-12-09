package chains

import (
	"context"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// A payout lane as estimatorsOf reads it: the networks it holds a ceiling for, and its dry run.
type estimatorTestLane struct {
	ceilings map[uuid.UUID]treasurycustody.PayoutCeiling
}

func (l *estimatorTestLane) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return l.ceilings
}

func (l *estimatorTestLane) EstimatePayoutFee(context.Context, outbound.FeeQuestion) (*big.Int, error) {
	return big.NewInt(1), nil
}

type estimatorTestChain struct {
	ceilingTestChain
	lane *estimatorTestLane
}

func (c *estimatorTestChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.lane)
}

// Every family with a payout lane prices a payout before it is created, on each network that lane pays out on; a chain
// without a lane prices none, so the New payout form's fee line is never another lane's guess.
func TestEveryPayoutFamilyPricesItsOwnPayouts(t *testing.T) {
	t.Parallel()
	for name, chain := range map[string]Chain{
		"xrpl": &xrplChain{}, "tron": &tronChain{}, "solana": &solanaChain{}, "bitcoin": &bitcoinChain{},
		"evm": &evmChain{},
	} {
		provider, ok := chain.(PayoutFeeEstimatorProvider)
		if !ok {
			t.Errorf("%s prices no payout", name)
			continue
		}
		if estimators := provider.PayoutFeeEstimators(); len(estimators) != 0 {
			t.Errorf("%s without a payout lane prices %v", name, estimators)
		}
	}
	paid, other := uuid.New(), uuid.New()
	lane := &estimatorTestLane{ceilings: map[uuid.UUID]treasurycustody.PayoutCeiling{paid: {Fee: big.NewInt(20)}}}
	collected := CollectPayoutFeeEstimators([]Chain{
		&estimatorTestChain{lane: lane}, &describerTestChain{ids: []uuid.UUID{other}},
	})
	if len(collected) != 1 || collected[paid] != outbound.FeeEstimator(lane) {
		t.Fatalf("collected = %v, want the lane on the one network it pays out on", collected)
	}
}
