package chains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
)

// Constants, not knobs: both timeouts must fit inside the lease together.
const (
	evmOutboundLeaseDuration      = 2 * time.Minute
	evmOutboundObservationTimeout = 30 * time.Second
	evmOutboundBroadcastTimeout   = 30 * time.Second
	evmOutboundRetryDelay         = 15 * time.Second
	evmOutboundPollInterval       = 30 * time.Second
)

var errNoFeePolicy = errors.New("no fee policy")

type evmOutboundConfig struct {
	Enabled bool `env:"EVM_OUTBOUND_ENABLED, default=false"`
	// Tests only: zero polls every evmOutboundPollInterval.
	PollInterval time.Duration
}

// Each running network's newest fee policy revision; a built-in network takes its compiled default as its first,
// an added one the limits in its settings. A network without a valid one pays and sweeps nothing while its deposits run, and refused says why.
func (c *evmChain) feePolicies(ctx context.Context) (map[int64]evmoutbound.NetworkPolicy, map[int64]error, error) {
	added, _ := c.addedNetworks()
	settings := make(map[int64]*evmoutbound.NetworkPolicy, len(added))
	for _, spec := range added {
		settings[spec.chainID] = spec.fees
	}
	managers := c.registry.GetEVMManagers()
	chainIDs := make(map[uuid.UUID]int64, len(managers))
	networkIDs := make([]uuid.UUID, 0, len(managers))
	for chainID, manager := range managers {
		networkID := manager.GetBlockchainID()
		chainIDs[networkID] = chainID
		networkIDs = append(networkIDs, networkID)
		policy, ok := evmoutbound.DefaultPolicy(chainID)
		reason := "the compiled default"
		if fees := settings[chainID]; fees != nil {
			policy, ok, reason = *fees, true, "the settings of its first start"
		}
		if ok {
			_, err := evmoutbound.WritePolicyRevision(c.deps.DB.WithContext(ctx), networkID, 0, policy,
				"fiatless", reason)
			if err != nil && !errors.Is(err, evmoutbound.ErrPolicyRevisionTaken) {
				return nil, nil, fmt.Errorf("seed the fee policy of network eip155:%d: %w", chainID, err)
			}
		}
	}
	newest, invalid, err := evmoutbound.NewestPolicies(ctx, c.deps.DB, networkIDs)
	if err != nil {
		return nil, nil, err
	}
	policies, refused := make(map[int64]evmoutbound.NetworkPolicy), make(map[int64]error)
	for networkID, chainID := range chainIDs {
		if revision, ok := newest[networkID]; ok {
			policies[chainID] = revision.Policy
			continue
		}
		refused[chainID] = fmt.Errorf("%w: it pays and sweeps nothing until its fee limits are set on its network "+
			"page and the api restarts", cmp.Or(invalid[networkID], errNoFeePolicy))
		applog.L().Error("EVM network sends nothing; its deposits continue",
			"network", fmt.Sprintf("eip155:%d", chainID), "error", refused[chainID])
	}
	return policies, refused, nil
}
