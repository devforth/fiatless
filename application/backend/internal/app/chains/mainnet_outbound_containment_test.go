package chains

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/config"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"
)

// These tests pin the A0 containment refusals (docs/V1-DEFINITION-OF-DONE.md):
// while a chain's withdrawal lane has verified double-pay or strand defects —
// or no consolidation lane to fund the treasury it spends from — enabling
// outbound on MAINNET must refuse startup. Deposit-only mainnet composes.
//
// Each refusal must be REMOVED in the same commit that completes that chain's
// A0 work, and these tests deleted or inverted with it. Each case also proves
// the gate is not stuck shut: off-mainnet the same configuration proceeds past
// the refusal (and fails later for the unrelated reason the fixture provides
// no wallet manager or node client).
func TestMainnetOutboundContainmentRefusals(t *testing.T) {
	type result struct {
		err error
	}
	cases := []struct {
		name string
		run  func(mode config.Mode, enabled bool) result
		// nextGateError is the post-refusal error the testnet+enabled probe
		// hits, proving execution moved PAST the mainnet arm.
		nextGateError string
	}{
		{
			name: "solana",
			run: func(mode config.Mode, enabled bool) result {
				c := &solanaChain{cfg: solanaConfig{Mode: mode, Outbound: solanaoutbound.TaskConfig{Enabled: enabled}}}
				worker, err := c.buildWithdrawalWorker(uuid.New())
				if worker != nil {
					t.Fatal("no fixture path may compose a real worker")
				}
				return result{err}
			},
			nextGateError: "wallet manager",
		},
		{
			name: "xrpl",
			run: func(mode config.Mode, enabled bool) result {
				c := &xrplChain{cfg: xrplConfig{Mode: mode, Outbound: xrploutbound.TaskConfig{Enabled: enabled}}}
				worker, err := c.buildWithdrawalWorker(uuid.New())
				if worker != nil {
					t.Fatal("no fixture path may compose a real worker")
				}
				return result{err}
			},
			nextGateError: "wallet manager",
		},
		{
			name: "tron",
			run: func(mode config.Mode, enabled bool) result {
				c := &tronChain{cfg: tronConfig{Mode: mode, Outbound: tronoutbound.TaskConfig{Enabled: enabled}}}
				worker, err := c.buildWithdrawalWorker(uuid.New())
				if worker != nil {
					t.Fatal("no fixture path may compose a real worker")
				}
				return result{err}
			},
			nextGateError: "node client",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Mainnet + outbound enabled: refused, and the message says why
			// and where the exit is.
			got := tc.run(config.ModeMainnet, true)
			if got.err == nil || !strings.Contains(got.err.Error(), "refused on mainnet") {
				t.Fatalf("mainnet outbound must refuse startup, got %v", got.err)
			}
			if !strings.Contains(got.err.Error(), "V1-DEFINITION-OF-DONE") {
				t.Fatalf("refusal must name its removal criterion, got %v", got.err)
			}

			// Mainnet deposit-only: allowed (Bitcoin's rule — leaving coins
			// where they landed is the operator's cost decision).
			got = tc.run(config.ModeMainnet, false)
			if got.err != nil {
				t.Fatalf("mainnet deposit-only must compose, got %v", got.err)
			}

			// Off-mainnet the gate opens: same enabled config proceeds past
			// the refusal to the fixture's genuine next failure.
			got = tc.run(config.ModeTestnet, true)
			if got.err == nil || strings.Contains(got.err.Error(), "refused on mainnet") {
				t.Fatalf("testnet outbound must pass the mainnet gate, got %v", got.err)
			}
			if !strings.Contains(got.err.Error(), tc.nextGateError) {
				t.Fatalf("testnet probe should fail at the NEXT gate (%q), got %v", tc.nextGateError, got.err)
			}
		})
	}
}

// The EVM decision is a pure function because its inputs (the resolved policy
// switch and the composed sweep worker) are computed mid-Provision.
func TestMainnetEVMOutboundContainmentRefusal(t *testing.T) {
	if err := refuseMainnetEVMOutboundWithoutSweep(
		true, false, config.ModeMainnet); err == nil ||
		!strings.Contains(err.Error(), "refused on mainnet") {
		t.Fatalf("mainnet EVM outbound without a sweep lane must refuse, got %v", err)
	}
	if err := refuseMainnetEVMOutboundWithoutSweep(
		false, false, config.ModeMainnet); err != nil {
		t.Fatalf("mainnet deposit-only EVM must compose, got %v", err)
	}
	if err := refuseMainnetEVMOutboundWithoutSweep(
		true, false, config.ModeTestnet); err != nil {
		t.Fatalf("testnet EVM outbound must pass the gate, got %v", err)
	}
	// The gate opens on the COMPOSED lane, which is the whole point: a treasury
	// that something refills may be spent from.
	if err := refuseMainnetEVMOutboundWithoutSweep(
		true, true, config.ModeMainnet); err != nil {
		t.Fatalf("mainnet EVM outbound with a composed sweep lane must compose, got %v", err)
	}
}
