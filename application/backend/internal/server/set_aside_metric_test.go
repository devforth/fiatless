package server

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
)

// Only an item waiting for an operator counts: one still failing may yet recover on its own.
func TestTheSetAsideMetricCountsOnlyItemsWaitingForAnOperator(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	ownerDB := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	mustSeed(t, ownerDB, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Metric', 'MTR', true)`,
		coinID, "metric-"+coinID.String()[:8])
	mustSeed(t, ownerDB, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Metric', 'MTR', ?, true)`, chainID, "metric-"+chainID.String()[:8], coinID)
	mustSeed(t, ownerDB, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'metric test', 'MTR', 'METRIC_TEST')`, blockchainID, chainID)
	for range quarantine.Threshold {
		if err := quarantine.Fail(ownerDB, quarantine.Item{
			Lane: quarantine.Payout, ID: uuid.New(), BlockchainID: blockchainID,
		}, "withdrawal_not_admitted_for_signing"); err != nil {
			t.Fatal(err)
		}
	}
	waiting := uuid.New()
	for range quarantine.Threshold {
		if err := quarantine.Fail(ownerDB, quarantine.Item{
			Lane: quarantine.Payout, ID: waiting, BlockchainID: blockchainID,
		}, "settlement_refused"); err != nil {
			t.Fatal(err)
		}
	}
	if err := quarantine.Fail(ownerDB, quarantine.Item{
		Lane: quarantine.History, ID: uuid.New(), BlockchainID: blockchainID,
	}, "history_claim_refused"); err != nil {
		t.Fatal(err)
	}

	rendered, err := newMetricsCollector(openRuntimeDatabase(t, ownerDB), nil, nil).render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	if !strings.Contains(rendered, `fiatless_lane_items_quarantined{lane="payout"} 1`+"\n") ||
		strings.Contains(rendered, `fiatless_lane_items_quarantined{lane="history"}`) {
		t.Fatalf("want one payout waiting and no history item counted:\n%s", rendered)
	}
}
