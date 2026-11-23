package chains

import (
	"context"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ops"
)

// The network as its policy rows bind: by chain id on EIP-155, by runtime reference elsewhere.
func (chain sweepPolicyChain) network(blockchainID uuid.UUID, chainID int64, reference string) evmsweep.PolicyNetwork {
	network := evmsweep.PolicyNetwork{
		BlockchainID: blockchainID, Namespace: chain.namespace, Reference: reference,
		ReferenceMaxBlockGap: chain.referenceMaxBlockGap,
	}
	if chain.namespace == "" {
		network.Namespace, network.ChainID, network.Reference = evmsweep.EIP155Profile.Namespace, chainID, ""
	}
	return network
}

// Read at the lane's start and each session tick, the networks' defaults written first: no restart applies a change.
func (chain sweepPolicyChain) livePolicies(
	ctx context.Context, db *gorm.DB, networks []evmsweep.PolicyNetwork,
) (*evmsweep.LivePolicies, error) {
	ids := make([]uuid.UUID, 0, len(networks))
	for _, network := range networks {
		ids = append(ids, network.BlockchainID)
	}
	live, err := evmsweep.NewLivePolicies(ctx, db, networks, func(ctx context.Context) error {
		_, err := ops.ReconcileSweepDefaults(ctx, db, ids, evmsweep.DefaultSweepPolicy, evmsweep.ValidateEnteredPolicy)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if len(live.AssetKeys(id)) > 0 {
			return live, nil
		}
	}
	applog.L().Warn("sweeping is on and no asset sweeps yet, so nothing is consolidated: an asset with no default "+
		"waits for a minimum, set on its network page or with fiatless set-sweep-policy, the native asset's first; "+
		"it applies at the next tick", "chain", chain.label)
	return live, nil
}
