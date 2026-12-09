package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Only an item waiting for an operator counts: one still failing may yet recover on its own.
func TestTheSetAsideMetricCountsOnlyItemsWaitingForAnOperator(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	mustSeed(t, ownerDB, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Metric', 'MTR')`,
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

// A key that derives another address sets its wallet's asset aside at once (owner, 11-26): its own gauge names the
// network, and the count of items set aside after five failures leaves it out.
func TestADepositKeyMismatchIsCountedApartFromTheItemsThatFailedFiveTimes(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	sweepItem := func(wallet moneyWallet) quarantine.Item {
		return quarantine.Item{Lane: quarantine.SweepItem, ID: wallet.depositID, BlockchainID: n.blockchainID,
			ChainAssetID: &n.assetID}
	}
	for range 2 {
		if err := quarantine.SetAside(db, sweepItem(n.depositWallet(t)), outbound.DepositKeyMismatchCode); err != nil {
			t.Fatal(err)
		}
	}
	failing := sweepItem(n.depositWallet(t))
	for range quarantine.Threshold {
		if err := quarantine.Fail(db, failing, "token_refuses_the_transfer"); err != nil {
			t.Fatal(err)
		}
	}
	rendered := renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, fmt.Sprintf(`fiatless_deposit_keys_set_aside{network="%s",network_id="%s"}`, n.code(),
		n.blockchainID), 2, 0)
	requireGauge(t, rendered, `fiatless_lane_items_quarantined{lane="sweep_item"}`, 1, 0)
}
