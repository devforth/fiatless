package chains

import "fiatless/internal/evmsweep"

// Distinct from the withdrawal lane's "tron-grpc" so an audit can tell which lane wrote a row.
const tronSweepProviderID = "tron-sweep-grpc"

func resolveTronSweepPolicies(
	config evmsweep.TronSweepTaskConfig,
	policies []evmsweep.AssetPolicy,
) (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		tronSweepPolicyChain, config.Enabled, config.PollInterval, policies, nil,
	)
}
