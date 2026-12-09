package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
)

type stubCaller struct {
	response string
	err      error
	method   string
	params   []any
}

func (c *stubCaller) Call(_ context.Context, method string, params ...any) (json.RawMessage, error) {
	c.method, c.params = method, params
	if c.err != nil {
		return nil, c.err
	}
	return json.RawMessage(c.response), nil
}

func nodeWith(t *testing.T, response string) (*NodeRPC, *stubCaller) {
	t.Helper()
	caller := &stubCaller{response: response}
	node, err := NewNodeRPC(caller)
	if err != nil {
		t.Fatalf("compose the node: %v", err)
	}
	return node, caller
}

func TestEstimateSmartFeeReadsCoresUnit(t *testing.T) {
	t.Parallel()
	// 0.00012 BTC/kvB is 12 sat/vB: 0.00012 * 100_000_000 / 1000.
	node, caller := nodeWith(t, `{"feerate":0.00012,"blocks":6}`)
	btcPerKvB, err := node.EstimateSmartFee(context.Background(), 6)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if btcPerKvB != 0.00012 {
		t.Fatalf("read %v BTC/kvB, want 0.00012", btcPerKvB)
	}
	if caller.method != "estimatesmartfee" {
		t.Fatalf("called %q", caller.method)
	}
	if len(caller.params) != 1 || caller.params[0] != 6 {
		t.Fatalf("passed %v, want the confirmation target 6", caller.params)
	}

	rate, err := bitcoinutxo.FeeRate(context.Background(), node, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 500,
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if rate != 12 {
		t.Fatalf("converted to %d sat/vB, want 12", rate)
	}
}

func TestNoEstimateIsUnavailableNotFree(t *testing.T) {
	t.Parallel()
	node, _ := nodeWith(t, `{"errors":["Insufficient data or no feerate found"],"blocks":0}`)
	if _, err := node.EstimateSmartFee(context.Background(), 6); err == nil {
		t.Fatal("a response with no feerate was accepted")
	}

	source, err := NewPolicyFeeSource(node, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 500,
	})
	if err != nil {
		t.Fatalf("compose the fee source: %v", err)
	}
	_, err = source.FeeRate(context.Background())
	if !errors.Is(err, bitcoinutxo.ErrFeeRateUnavailable) {
		t.Fatalf("got %v, want ErrFeeRateUnavailable", err)
	}
}

func TestAnAbsurdEstimateIsRefusedNotClamped(t *testing.T) {
	t.Parallel()
	node, _ := nodeWith(t, `{"feerate":0.05,"blocks":6}`) // 5000 sat/vB
	source, err := NewPolicyFeeSource(node, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 500,
	})
	if err != nil {
		t.Fatalf("compose the fee source: %v", err)
	}
	rate, err := source.FeeRate(context.Background())
	if !errors.Is(err, bitcoinutxo.ErrFeeRateOutOfPolicy) {
		t.Fatalf("got (%d, %v), want ErrFeeRateOutOfPolicy", rate, err)
	}
	if rate != 0 {
		t.Fatalf("a refused estimate still returned %d sat/vB", rate)
	}
}

func TestAQuietNetworkIsClampedUpToTheFloor(t *testing.T) {
	node, _ := nodeWith(t, `{"feerate":0.00000100,"blocks":6}`) // 0.1 sat/vB -> ceil 1
	source, err := NewPolicyFeeSource(node, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 5, MaximumSatPerVByte: 500,
	})
	if err != nil {
		t.Fatalf("compose the fee source: %v", err)
	}
	rate, err := source.FeeRate(context.Background())
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if rate != 5 {
		t.Fatalf("got %d sat/vB, want the floor 5", rate)
	}
}

func TestAnUnusablePolicyIsRefusedAtComposition(t *testing.T) {
	t.Parallel()
	node, _ := nodeWith(t, `{"feerate":0.00012,"blocks":6}`)
	for name, policy := range map[string]bitcoinutxo.FeeRatePolicy{
		"ceiling below floor": {ConfirmationTarget: 6, MinimumSatPerVByte: 100, MaximumSatPerVByte: 10},
		"no target":           {ConfirmationTarget: 0, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10},
		"target beyond core":  {ConfirmationTarget: 5000, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10},
		"no floor":            {ConfirmationTarget: 6, MinimumSatPerVByte: 0, MaximumSatPerVByte: 10},
	} {
		if _, err := NewPolicyFeeSource(node, policy); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if _, err := NewPolicyFeeSource(nil, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
	}); err == nil {
		t.Fatal("a nil estimator was accepted")
	}
}
