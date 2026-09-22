package chains

import (
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
)

// sweepPolicyChain is what differs between the four chains' sweep policy
// resolution: the label every refusal carries, the settings it names, and how
// a policy is bound to its network.
type sweepPolicyChain struct {
	// label prefixes every refusal: "Tron sweep policies require ...".
	label string
	// env is the shared prefix of the chain's sweep settings: <env>_ENABLED
	// and <env>_POLL_INTERVAL.
	env string
	// namespace is the CAIP-2 namespace a policy binds to through the runtime
	// reference. Empty on EIP-155, where each entry names its chain_id instead.
	namespace string
	// referenceMaxBlockGap is the chain's own default for the freshness bound.
	referenceMaxBlockGap int64
}

var (
	evmSweepPolicyChain = sweepPolicyChain{
		label: "EVM", env: "EVM_SWEEP",
		referenceMaxBlockGap: evmsweep.DefaultReferenceMaxBlockGap,
	}
	tronSweepPolicyChain = sweepPolicyChain{
		label: "Tron", env: "TRON_SWEEP", namespace: evmsweep.TronProfile.Namespace,
		referenceMaxBlockGap: evmsweep.TronReferenceMaxBlockGap,
	}
	solanaSweepPolicyChain = sweepPolicyChain{
		label: "Solana", env: "SOLANA_SWEEP", namespace: evmsweep.SolanaProfile.Namespace,
		referenceMaxBlockGap: evmsweep.SolanaReferenceMaxBlockGap,
	}
	xrplSweepPolicyChain = sweepPolicyChain{
		label: "XRPL", env: "XRPL_SWEEP", namespace: evmsweep.XRPLProfile.Namespace,
		referenceMaxBlockGap: evmsweep.XRPLReferenceMaxBlockGap,
	}
)

// resolveSweepPolicies validates the sweep settings and builds the policy
// set from database rows.
func resolveSweepPolicies(
	chain sweepPolicyChain,
	enabled bool,
	pollInterval time.Duration,
	policies []evmsweep.AssetPolicy,
	feeCheck func() error,
) (evmsweep.PolicySet, bool, error) {
	if !enabled {
		// Another replica may own the sweep worker; policies with this switch off are fine.
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if feeCheck != nil {
		if err := feeCheck(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
	}
	if err := tasks.ValidatePollInterval(chain.env+"_POLL_INTERVAL", pollInterval); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	// No policies is the default. Say so: an idle lane looks like a healthy one.
	if len(policies) == 0 {
		applog.L().Warn(
			"sweeping is on and no asset has a sweep policy, so nothing will be "+
				"consolidated; enter a policy from the operator console",
			"chain", chain.label)
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}
