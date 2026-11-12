package treasurycustody

import (
	"math/big"
	"testing"
	"time"
)

// A refused asset says why it pays nothing and since when: a token's refusal is the treasury's own transfer,
// any other asset's is its node's dry run. The same row unrefused pays and says nothing.
func TestARefusedAssetSaysWhyItPaysNothingAndSinceWhen(t *testing.T) {
	since := time.Date(2026, 10, 13, 9, 30, 0, 0, time.UTC)
	decimals := int32(18)
	gate := "100"
	native := overviewRow{Native: true, NativeDecimals: &decimals, LedgerAvailable: "1", Held: "0", GateTreasury: &gate}
	ceiling := PayoutCeiling{Fee: big.NewInt(1e15), TokenFee: big.NewInt(1e15), LedgerFee: big.NewInt(1e15)}
	for token, code := range map[bool]string{true: TokenRefusesTreasury, false: NodeRefusesTransfer} {
		row := overviewRow{Namespace: "eip155", Symbol: "USDT", Payable: true, Token: token, LedgerAvailable: "100",
			Held: "0", GateTreasury: &gate, RefusedAt: &since, ScannerAdmits: true}
		asset, err := assetOverview(row)
		if err != nil {
			t.Fatal(err)
		}
		if asset.TransferRefusal == nil || asset.TransferRefusal.Code != code || !asset.TransferRefusal.Since.Equal(since) {
			t.Fatalf("token=%t: the refusal reads %+v, want %s since %s", token, asset.TransferRefusal, code, since)
		}
		if payable, err := payableFor(row, native, ceiling, nil); err != nil || !payable.IsZero() {
			t.Fatalf("token=%t: a refused asset pays %s (%v), want 0", token, payable, err)
		}
		row.RefusedAt = nil
		if asset, err := assetOverview(row); err != nil || asset.TransferRefusal != nil {
			t.Fatalf("token=%t: an unrefused asset reads %+v (%v), want no refusal", token, asset.TransferRefusal, err)
		}
		if payable, err := payableFor(row, native, ceiling, nil); err != nil || payable.String() != "100" {
			t.Fatalf("token=%t: the unrefused asset pays %s (%v), want 100", token, payable, err)
		}
		// The payout reservation guard refuses while the network's scanner has stopped.
		row.ScannerAdmits = false
		if payable, err := payableFor(row, native, ceiling, nil); err != nil || !payable.IsZero() {
			t.Fatalf("token=%t: an asset whose scanner has stopped pays %s (%v), want 0", token, payable, err)
		}
		// The claim's hold refuses every payout until the operator accepts a restore's recovery.
		row.ScannerAdmits, row.RecoveryHeld = true, true
		if payable, err := payableFor(row, native, ceiling, nil); err != nil || !payable.IsZero() {
			t.Fatalf("token=%t: an asset pays %s (%v) while a recovery is open, want 0", token, payable, err)
		}
	}
}
