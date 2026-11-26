package chains

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/config"
	"fiatless/internal/evmsweep"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/xrploutbound"
)

func TestMainnetOutboundContainmentRefusals(t *testing.T) {
	t.Parallel()
	type result struct {
		err error
	}
	cases := []struct {
		name string
		run  func(mode config.Mode, enabled bool) result
		// The error the testnet probe hits next, proving it got past the mainnet arm.
		nextGateError string
		// The refusal names both settings, so one restart clears it.
		settings []string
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
			settings:      []string{"SOLANA_OUTBOUND_ENABLED", "SOLANA_SWEEP_ENABLED", "devnet"},
		},
		{
			name: "solana sweep",
			run: func(mode config.Mode, enabled bool) result {
				c := &solanaChain{cfg: solanaConfig{Mode: mode, Sweep: evmsweep.SolanaSweepTaskConfig{Enabled: enabled}}}
				worker, err := c.buildSweepWorker(uuid.New(), false)
				if worker != nil {
					t.Fatal("no fixture path may compose a real worker")
				}
				return result{err}
			},
			nextGateError: "wallet manager",
			settings:      []string{"SOLANA_SWEEP_ENABLED=true", "SOLANA_OUTBOUND_ENABLED", "devnet"},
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
			settings:      []string{"XRPL_OUTBOUND_ENABLED", "XRPL_SWEEP_ENABLED", "testnet"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run(config.ModeMainnet, true)
			if got.err == nil || !strings.Contains(got.err.Error(), "refused on mainnet") {
				t.Fatalf("mainnet outbound must refuse startup, got %v", got.err)
			}
			for _, want := range append(tc.settings, "since September 2026.", "deposit-only",
				"a release lifts this refusal once that re-acceptance passes") {
				if !strings.Contains(got.err.Error(), want) {
					t.Fatalf("refusal %q does not name %q", got.err, want)
				}
			}

			got = tc.run(config.ModeMainnet, false)
			if got.err != nil {
				t.Fatalf("mainnet deposit-only must compose, got %v", got.err)
			}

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
