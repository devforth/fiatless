package chains

import (
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
)

type sweepPolicyChain struct {
	label string
	env   string
	// Empty on EIP-155, where each policy binds by chain_id instead.
	namespace            string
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
	if len(policies) == 0 {
		applog.L().Warn(
			"sweeping is on and no asset has a sweep policy, so nothing will be "+
				"consolidated; set one with fiatless set-sweep-policy, the native asset's first, then restart",
			"chain", chain.label)
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}
