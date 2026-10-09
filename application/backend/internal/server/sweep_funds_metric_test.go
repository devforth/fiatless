package server

import (
	"fmt"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

// The gauge exists while a network has queued sweeps and counts only those the project cannot hold; the counting
// itself is pinned by the lanes' shortage tests, which plan real holds.
func TestTheNativeFundsGaugeIsPresentWhileSweepsAreQueued(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	db, n := evmMoneyNetwork(t)
	series := fmt.Sprintf(`fiatless_sweeps_waiting_for_native_funds{network_id="%s"}`, n.blockchainID)

	n.sweepItem(t, n.depositWallet(t), "settled", "", time.Hour, time.Hour)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
	n.sweepItem(t, n.depositWallet(t), "queued", "", time.Hour, time.Hour)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 0, 0)
}
