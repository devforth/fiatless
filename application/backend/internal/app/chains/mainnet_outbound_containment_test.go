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

func TestMainnetOutboundContainmentRefusals(t *testing.T) {
	type result struct {
		err error
	}
	cases := []struct {
		name string
		run  func(mode config.Mode, enabled bool) result
		// The error the testnet probe hits next, proving it got past the mainnet arm.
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
			got := tc.run(config.ModeMainnet, true)
			if got.err == nil || !strings.Contains(got.err.Error(), "refused on mainnet") {
				t.Fatalf("mainnet outbound must refuse startup, got %v", got.err)
			}
			if !strings.Contains(got.err.Error(), "V1-DEFINITION-OF-DONE") {
				t.Fatalf("refusal must name its removal criterion, got %v", got.err)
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
	if err := refuseMainnetEVMOutboundWithoutSweep(
		true, true, config.ModeMainnet); err != nil {
		t.Fatalf("mainnet EVM outbound with a composed sweep lane must compose, got %v", err)
	}
}
