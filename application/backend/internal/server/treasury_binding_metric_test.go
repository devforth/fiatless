package server

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A halted treasury is one series naming its network by code, for TreasuryBindingHalted to print; a running one none.
func TestTheHaltedTreasuryMetricNamesItsNetwork(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	coinID, chainID, halted, running := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	code := "tron-" + chainID.String()[:8]
	mustSeed(t, ownerDB, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
		coinID, "trx-"+coinID.String()[:8])
	mustSeed(t, ownerDB, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, code, coinID)
	for name, network := range map[string]uuid.UUID{"METRIC_HALTED": halted, "METRIC_RUNNING": running} {
		mustSeed(t, ownerDB, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'binding metric test', 'TRX', ?)`, network, chainID, name)
	}
	collector := newMetricsCollector(openRuntimeDatabase(t, ownerDB), nil, nil)
	collector.halts = func() []provisioning.TreasuryHalt { return []provisioning.TreasuryHalt{{BlockchainID: halted}} }
	rendered, err := collector.render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	want := `fiatless_treasury_binding_halted{network="` + code + `",network_id="` + halted.String() + `"} 1` + "\n"
	if !strings.Contains(rendered, want) || strings.Count(rendered, "fiatless_treasury_binding_halted{") != 1 {
		t.Fatalf("want only %s in:\n%s", want, rendered)
	}
}
