package evmsweep

import "fiatless/internal/sweeps"

// What moved to internal/sweeps, under the names the engine and its callers use until it is deleted.
type (
	AssetPolicy               = sweeps.AssetPolicy
	PolicySet                 = sweeps.PolicySet
	LivePolicies              = sweeps.LivePolicies
	PolicyNetwork             = sweeps.PolicyNetwork
	policySource              = sweeps.PolicySource
	NativePlanningRPC         = sweeps.NativePlanningRPC
	ERC20PlanningRPC          = sweeps.ERC20PlanningRPC
	NativePlanningRPCError    = sweeps.NativePlanningRPCError
	ERC20PlanningRPCError     = sweeps.ERC20PlanningRPCError
	NativeObservationRPCError = sweeps.NativeObservationRPCError
	ERC20ObservationRPCError  = sweeps.ERC20ObservationRPCError
)

var (
	NewPolicySet          = sweeps.NewPolicySet
	ValidateEnteredPolicy = sweeps.ValidateEnteredPolicy
	NewLivePolicies       = sweeps.NewLivePolicies
	TronFeePolicyDigest   = sweeps.TronFeePolicyDigest
	SolanaFeePolicyDigest = sweeps.SolanaFeePolicyDigest
	XRPLFeePolicyDigest   = sweeps.XRPLFeePolicyDigest
)

const (
	DefaultObservationMaxAge    = sweeps.DefaultObservationMaxAge
	MinimumObservationMaxAge    = sweeps.MinimumObservationMaxAge
	DefaultReferenceMaxBlockGap = sweeps.DefaultReferenceMaxBlockGap
	TronReferenceMaxBlockGap    = sweeps.TronReferenceMaxBlockGap
	MinimumReferenceMaxBlockGap = sweeps.MinimumReferenceMaxBlockGap
	MinimumProviderQuoteMaxAge  = sweeps.MinimumProviderQuoteMaxAge
)

var (
	ErrPolicyDrift                    = sweeps.ErrPolicyDrift
	ErrPolicyUnavailable              = sweeps.ErrPolicyUnavailable
	ErrNativePlanNode                 = sweeps.ErrNativePlanNode
	ErrERC20PlanNode                  = sweeps.ErrERC20PlanNode
	ErrNativeObservationNode          = sweeps.ErrNativeObservationNode
	ErrERC20ObservationNode           = sweeps.ErrERC20ObservationNode
	ErrUnsupportedSweepAccount        = sweeps.ErrUnsupportedSweepAccount
	ErrUnsupportedERC20TransferReturn = sweeps.ErrUnsupportedERC20TransferReturn
	ErrTronPlanningNode               = sweeps.ErrTronPlanningNode
	ErrTronTRC20PlanNode              = sweeps.ErrTronTRC20PlanNode
	ErrTronTokenLegOverTheFeeLimit    = sweeps.ErrTronTokenLegOverTheFeeLimit
	ErrSolanaPlanningNode             = sweeps.ErrSolanaPlanningNode
	ErrSolanaSPLPlanNode              = sweeps.ErrSolanaSPLPlanNode
	ErrXRPLPlanningNode               = sweeps.ErrXRPLPlanningNode
	ErrXRPLBalanceBehindLedger        = sweeps.ErrXRPLBalanceBehindLedger
	ErrXRPLReserveUnobserved          = sweeps.ErrXRPLReserveUnobserved
)
