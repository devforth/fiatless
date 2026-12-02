package runtime

import "testing"

// Ledgers 1-32569 of the network whose reference is "0" were lost in 2012: network data, not a mode branch.
func TestTheHistoryFloorLedgerIsNetworkData(t *testing.T) {
	for reference, want := range map[string]int64{MainnetReference: 32570, "1": 1, "21338": 1} {
		if got := (Config{}).floorLedger(reference); got != want {
			t.Fatalf("network %s floors history at ledger %d, want %d", reference, got, want)
		}
	}
	if got := (Config{HistoryFloorLedger: 9}).floorLedger(MainnetReference); got != 9 {
		t.Fatalf("XRPL_HISTORY_FLOOR_LEDGER=9 floors history at ledger %d", got)
	}
}
