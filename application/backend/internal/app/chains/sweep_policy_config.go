package chains

import "fiatless/internal/sweeps"

type sweepPolicyChain struct {
	label string
	// Empty on EIP-155, where each policy binds by chain_id instead.
	namespace            string
	referenceMaxBlockGap int64
}

var (
	evmSweepPolicyChain = sweepPolicyChain{
		label:                "EVM",
		referenceMaxBlockGap: sweeps.DefaultReferenceMaxBlockGap,
	}
	tronSweepPolicyChain = sweepPolicyChain{
		label: "Tron", namespace: sweeps.TronProfile.Namespace,
		referenceMaxBlockGap: sweeps.TronReferenceMaxBlockGap,
	}
	solanaSweepPolicyChain = sweepPolicyChain{
		label: "Solana", namespace: sweeps.SolanaProfile.Namespace,
		referenceMaxBlockGap: sweeps.SolanaReferenceMaxBlockGap,
	}
	xrplSweepPolicyChain = sweepPolicyChain{
		label: "XRPL", namespace: sweeps.XRPLProfile.Namespace,
		referenceMaxBlockGap: sweeps.XRPLReferenceMaxBlockGap,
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
