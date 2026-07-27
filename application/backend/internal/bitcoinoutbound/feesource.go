package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/bitcoinutxo"
)

// EstimateSmartFee asks Core for a fee rate in BTC per kilovbyte.
//
// The unit is Core's, not this codebase's: bitcoinutxo.FeeRate does the
// conversion to sat/vB and the rounding, in one place, so that the rounding
// direction (always up, against the relay floor) is decided once.
//
// A response carrying `errors` and no feerate is Core saying it has no estimate
// — a fresh or resyncing node does exactly this. It is returned as zero, which
// FeeRate turns into ErrFeeRateUnavailable, because the correct response is to
// wait rather than substitute a guess that would then be applied to every
// withdrawal in the window.
func (n *NodeRPC) EstimateSmartFee(ctx context.Context, target int) (float64, error) {
	if n == nil || n.client == nil {
		return 0, fmt.Errorf("bitcoin outbound node is not composed")
	}
	raw, err := n.client.Call(ctx, "estimatesmartfee", target)
	if err != nil {
		return 0, err
	}
	var decoded struct {
		FeeRate float64  `json:"feerate"`
		Errors  []string `json:"errors"`
		Blocks  int64    `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return 0, fmt.Errorf("decode estimatesmartfee: %w", err)
	}
	// The errors array is reported even when a rate IS present (Core includes
	// them alongside a usable estimate at times), so it is only fatal when there
	// is nothing usable. Reporting it either way would refuse good estimates.
	if decoded.FeeRate <= 0 && len(decoded.Errors) > 0 {
		return 0, fmt.Errorf("estimatesmartfee: %s", strings.Join(decoded.Errors, "; "))
	}
	return decoded.FeeRate, nil
}

var _ bitcoinutxo.FeeEstimator = (*NodeRPC)(nil)

// PolicyFeeSource binds a node estimator to this deployment's bounds. It exists
// so the worker holds a no-argument FeeRate call and the policy is fixed at
// composition rather than passed in per withdrawal, where a caller could vary
// it.
type PolicyFeeSource struct {
	estimator bitcoinutxo.FeeEstimator
	policy    bitcoinutxo.FeeRatePolicy
}

func NewPolicyFeeSource(
	estimator bitcoinutxo.FeeEstimator, policy bitcoinutxo.FeeRatePolicy,
) (*PolicyFeeSource, error) {
	if estimator == nil {
		return nil, fmt.Errorf("bitcoin fee source requires a node estimator")
	}
	// Validated here rather than on first use: a ceiling of zero would refuse
	// every withdrawal, and finding that out at startup is free.
	if _, err := bitcoinutxo.FeeRate(context.Background(), staticEstimator(0), policy); err != nil &&
		!errors.Is(err, bitcoinutxo.ErrFeeRateUnavailable) {
		return nil, err
	}
	return &PolicyFeeSource{estimator: estimator, policy: policy}, nil
}

func (s *PolicyFeeSource) FeeRate(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, fmt.Errorf("bitcoin fee source is not composed")
	}
	return bitcoinutxo.FeeRate(ctx, s.estimator, s.policy)
}

var _ FeeSource = (*PolicyFeeSource)(nil)

// staticEstimator lets the policy be validated without a node call. It returns
// zero, which reaches only the unavailable branch — every policy check runs
// before that point.
type staticEstimator float64

func (e staticEstimator) EstimateSmartFee(context.Context, int) (float64, error) {
	return float64(e), nil
}
