package chains

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"
)

// MODE GO-4, GO-5: Solana and XRPL payouts and sweeps compose on mainnet as on testnet. Both modes stop at the same next
// gate, which these fixtures leave unmet, so no mode refuses a lane the other composes.
func TestSolanaAndXRPLMoneyLanesComposeInBothModes(t *testing.T) {
	t.Parallel()
	lanes := []struct {
		name, next string
		build      func(config.Mode) error
	}{
		{"solana payouts", "wallet manager", func(mode config.Mode) error {
			c := &solanaChain{cfg: solanaConfig{Mode: mode, Outbound: solanaoutbound.TaskConfig{Enabled: true}}}
			_, err := c.buildWithdrawalWorker(uuid.New())
			return err
		}},
		{"solana sweeps", "wallet manager", func(mode config.Mode) error {
			c := &solanaChain{cfg: solanaConfig{Mode: mode}}
			_, _, err := c.buildSweepLane(uuid.New(), true)
			return err
		}},
		{"xrpl payouts", "wallet manager", func(mode config.Mode) error {
			c := &xrplChain{cfg: xrplConfig{Mode: mode, Outbound: xrploutbound.TaskConfig{Enabled: true}}}
			_, err := c.buildWithdrawalWorker(uuid.New())
			return err
		}},
		{"xrpl sweeps", "XRPL_NODE_URL", func(mode config.Mode) error {
			c := &xrplChain{cfg: xrplConfig{Mode: mode}}
			_, _, err := c.buildSweepLane(uuid.New(), true)
			return err
		}},
	}
	for _, lane := range lanes {
		for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
			if err := lane.build(mode); err == nil || !strings.Contains(err.Error(), lane.next) {
				t.Errorf("%s on %s stopped at %v, want the %s these fixtures leave out", lane.name, mode, err, lane.next)
			}
		}
	}
}

// OPS-1: a Solana or XRPL sweep lane with no history lane is left out and named on /readyz, not refused, so the
// chain's deposits and payouts run on; the network page and Sweep now get the same reason.
func TestASweepLaneWithNoHistoryIsLeftOutAndNamed(t *testing.T) {
	t.Parallel()
	solana := &solanaChain{cfg: solanaConfig{Mode: config.ModeMainnet}}
	if worker, planner, err := solana.buildSweepLane(uuid.New(), false); err != nil || worker != nil || planner != nil {
		t.Fatalf("Solana with no history composed %v %v %v, want the lane left out without an error", worker, planner, err)
	}
	xrpl := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	if worker, planner, err := xrpl.buildSweepLane(uuid.New(), false); err != nil || worker != nil || planner != nil {
		t.Fatalf("XRPL with no history composed %v %v %v, want the lane left out without an error", worker, planner, err)
	}
	for name, skipped := range map[string][]string{"solana": solana.SkippedSweeps(), "xrpl": xrpl.SkippedSweeps()} {
		if len(skipped) != 1 || !strings.Contains(skipped[0], "network "+name+":") ||
			!strings.Contains(skipped[0], "no wallet-history lane is composed") {
			t.Errorf("%s names its skipped sweep lane as %q", name, skipped)
		}
	}

	network := uuid.New()
	opener, ok := plannerOpeners(nil, solana.sweepSkipped, network)[network].(skippedSweepLane)
	if !ok || opener.SweepLaneSkipped() != solana.sweepSkipped {
		t.Fatalf("the network page's opener is %v, want the skipped lane with its reason", opener)
	}
	if plannerOpeners(nil, "", network) != nil {
		t.Fatal("a lane neither composed nor skipped named an opener")
	}
}
