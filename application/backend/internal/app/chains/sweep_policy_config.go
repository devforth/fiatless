package chains

import "fiatless/internal/evmsweep"

type sweepPolicyChain struct {
	label string
	// Empty on EIP-155, where each policy binds by chain_id instead.
	namespace            string
	referenceMaxBlockGap int64
}

var (
	evmSweepPolicyChain = sweepPolicyChain{
		label:                "EVM",
		referenceMaxBlockGap: evmsweep.DefaultReferenceMaxBlockGap,
	}
	tronSweepPolicyChain = sweepPolicyChain{
		label: "Tron", namespace: evmsweep.TronProfile.Namespace,
		referenceMaxBlockGap: evmsweep.TronReferenceMaxBlockGap,
	}
	solanaSweepPolicyChain = sweepPolicyChain{
		label: "Solana", namespace: evmsweep.SolanaProfile.Namespace,
		referenceMaxBlockGap: evmsweep.SolanaReferenceMaxBlockGap,
	}
	xrplSweepPolicyChain = sweepPolicyChain{
		label: "XRPL", namespace: evmsweep.XRPLProfile.Namespace,
		referenceMaxBlockGap: evmsweep.XRPLReferenceMaxBlockGap,
	}
)

// The lane's switch; its policies are read live (livePolicies).
func resolveSweepPolicies(enabled bool, feeCheck func() error) (bool, error) {
	if !enabled {
		return false, nil
	}
	if feeCheck != nil {
		if err := feeCheck(); err != nil {
			return false, err
		}
	}
	return true, nil
}
