package chains

import (
	"time"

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

// The lane's switch and schedule; its policies are read live (livePolicies).
func resolveSweepPolicies(
	chain sweepPolicyChain,
	enabled bool,
	pollInterval time.Duration,
	feeCheck func() error,
) (bool, error) {
	if !enabled {
		return false, nil
	}
	if feeCheck != nil {
		if err := feeCheck(); err != nil {
			return false, err
		}
	}
	if err := tasks.ValidatePollInterval(chain.env+"_POLL_INTERVAL", pollInterval); err != nil {
		return false, err
	}
	return true, nil
}
