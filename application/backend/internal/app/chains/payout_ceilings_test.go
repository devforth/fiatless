package chains

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

type ceilingTestChain struct {
	ceilings map[uuid.UUID]treasurycustody.PayoutCeiling
}

func (c *ceilingTestChain) Name() string                       { return "ceiling test" }
func (c *ceilingTestChain) Config() any                        { return c }
func (c *ceilingTestChain) ApplyProcessMode(config.Mode) error { return nil }
func (c *ceilingTestChain) BlockchainIDs() []uuid.UUID         { return nil }
func (c *ceilingTestChain) Init(Deps) (bool, error)            { return true, nil }
func (c *ceilingTestChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.ceilings
}

// Every family with a payout lane tells the treasury overview what its gate holds back; a chain without one is absent.
func TestEveryPayoutFamilyReportsItsCeilings(t *testing.T) {
	t.Parallel()
	for name, chain := range map[string]Chain{
		"xrpl": &xrplChain{}, "tron": &tronChain{}, "solana": &solanaChain{}, "bitcoin": &bitcoinChain{},
		"evm": &evmChain{},
	} {
		provider, ok := chain.(PayoutCeilingProvider)
		if !ok {
			t.Errorf("%s reports no payout ceilings", name)
			continue
		}
		if ceilings := provider.PayoutCeilings(); len(ceilings) != 0 {
			t.Errorf("%s without a payout lane reports %v", name, ceilings)
		}
	}
	networkID := uuid.New()
	collected := CollectPayoutCeilings([]Chain{
		&ceilingTestChain{ceilings: map[uuid.UUID]treasurycustody.PayoutCeiling{
			networkID: {Fee: big.NewInt(20)}, uuid.Nil: {Fee: big.NewInt(1)},
		}},
		&describerTestChain{},
	})
	if len(collected) != 1 || collected[networkID].Fee.String() != "20" {
		t.Fatalf("collected = %v, want the one real network's ceiling", collected)
	}
}
