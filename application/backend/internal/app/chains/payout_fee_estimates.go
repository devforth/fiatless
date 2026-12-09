package chains

import (
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// A network's payout fee estimator: its payout lane's own pricing as a dry run. A network absent from the map has no
// payout lane in this process.
type PayoutFeeEstimatorProvider interface {
	PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator
}

func CollectPayoutFeeEstimators(enabled []Chain) map[uuid.UUID]outbound.FeeEstimator {
	estimators := make(map[uuid.UUID]outbound.FeeEstimator)
	for _, chain := range enabled {
		if provider, ok := chain.(PayoutFeeEstimatorProvider); ok {
			for networkID, estimator := range provider.PayoutFeeEstimators() {
				estimators[networkID] = estimator
			}
		}
	}
	return estimators
}

// The networks a lane holds a ceiling for are the ones it pays out on; a lane that is off holds none.
type payoutLane interface {
	outbound.FeeEstimator
	PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling
}

func estimatorsOf(lane payoutLane) map[uuid.UUID]outbound.FeeEstimator {
	estimators := make(map[uuid.UUID]outbound.FeeEstimator)
	for networkID := range lane.PayoutCeilings() {
		estimators[networkID] = lane
	}
	return estimators
}

func (c *xrplChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.withdrawalWorker)
}

func (c *tronChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.withdrawalWorker)
}

func (c *solanaChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.withdrawalWorker)
}

func (c *bitcoinChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.withdrawalWorker)
}

func (c *evmChain) PayoutFeeEstimators() map[uuid.UUID]outbound.FeeEstimator {
	return estimatorsOf(c.withdrawalWorker)
}
