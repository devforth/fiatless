package chains

import "fiatless/internal/evmsweep"

// tronSweepProviderID labels this lane's rows; distinct from the withdrawal
// lane's "tron-grpc" so an audit can tell which lane wrote one.
const tronSweepProviderID = "tron-sweep-grpc"

// resolveTronSweepPolicies validates the Tron sweep configuration and returns
// the policy set plus whether sweeping is on.
func resolveTronSweepPolicies(
	config evmsweep.TronSweepTaskConfig,
	policiesJSON string,
	policies []evmsweep.AssetPolicy,
) (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		tronSweepPolicyChain, config.Enabled, config.PollInterval, policiesJSON, policies, nil,
	)
}
