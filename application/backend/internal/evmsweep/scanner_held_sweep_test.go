package evmsweep

import (
	"context"
	"strings"
	"testing"
)

// The reservation and execution claims' scanner gates are back-pressure: a tick they hold back fails nothing, spends
// nothing and names the wait with its network, and the next tick after the scanner caught up does the work.
func TestASweepTheScannerHoldsBackIsNamedAtEachClaim(t *testing.T) {
	f := newXRPLSweepFixture(t)
	ctx := context.Background()
	f.enrol(t)
	logs := captureWorkerLog(t)
	lag := func(blocks int) {
		t.Helper()
		if err := f.db.Exec(`UPDATE chain_sync_checkpoints SET scanner_lag = ? WHERE blockchain_id = ?`,
			blocks, f.blockchainID).Error; err != nil {
			t.Fatal(err)
		}
	}
	held := func(message string) {
		t.Helper()
		named := `msg="` + message + `" namespace=xrpl network_ids=[` + f.blockchainID.String() + `]`
		if !strings.Contains(logs.String(), named) {
			t.Fatalf("logged %q, want %s", logs.String(), named)
		}
		logs.Reset()
	}

	lag(5)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("a reservation tick behind the scanner = %v, want nil", err)
	}
	held("sweep reservation waits for the scanner; the next tick reserves")
	lag(0)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve once the scanner caught up: %v", err)
	}
	if status := f.text(t, `SELECT status FROM evm_sweep_items WHERE id = ?`, f.itemID); status != "reserved" {
		t.Fatalf("the item is %s, want reserved", status)
	}

	lag(5)
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("an execution tick behind the scanner = %v, want nil", err)
	}
	held("sweep execution waits for the scanner; the next tick sends")
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ?`,
		f.blockchainID); got != 0 {
		t.Fatalf("%d legs claimed behind the scanner, want none", got)
	}
	lag(0)
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("send once the scanner caught up: %v", err)
	}
	if strings.Contains(logs.String(), "waits for the scanner") {
		t.Fatalf("a tick that did its work named a wait: %s", logs.String())
	}
}
