package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/bitcoinutxo"
)

// EstimateSmartFee asks Core for a fee rate in BTC per kilovbyte;
// bitcoinutxo.FeeRate converts and rounds. No estimate (a resyncing node) is
// returned as zero, which FeeRate turns into ErrFeeRateUnavailable.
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
	// Core reports errors alongside a usable estimate at times; only fatal without one.
	if decoded.FeeRate <= 0 && len(decoded.Errors) > 0 {
		return 0, fmt.Errorf("estimatesmartfee: %s", strings.Join(decoded.Errors, "; "))
	}
	return decoded.FeeRate, nil
}

var _ bitcoinutxo.FeeEstimator = (*NodeRPC)(nil)

// PolicyFeeSource binds a node estimator to the deployment's fee bounds.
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
	// Validated at startup: a ceiling of zero would refuse every withdrawal.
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

// staticEstimator validates the policy without a node call.
type staticEstimator float64

func (e staticEstimator) EstimateSmartFee(context.Context, int) (float64, error) {
	return float64(e), nil
}
