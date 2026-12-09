package chains

import (
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// A network absent from the map has no payout lane in this process.
type PayoutCeilingProvider interface {
	PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling
}

func CollectPayoutCeilings(enabled []Chain) map[uuid.UUID]treasurycustody.PayoutCeiling {
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling)
	for _, chain := range enabled {
		provider, ok := chain.(PayoutCeilingProvider)
		if !ok {
			continue
		}
		for networkID, ceiling := range provider.PayoutCeilings() {
			if networkID != uuid.Nil {
				ceilings[networkID] = ceiling
			}
		}
	}
	return ceilings
}

func (c *xrplChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.withdrawalWorker.PayoutCeilings()
}

func (c *tronChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.withdrawalWorker.PayoutCeilings()
}

func (c *solanaChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.withdrawalWorker.PayoutCeilings()
}

func (c *bitcoinChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.withdrawalWorker.PayoutCeilings()
}

func (c *evmChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	return c.withdrawalWorker.PayoutCeilings()
}
