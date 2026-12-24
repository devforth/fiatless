package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// XRPL holds XRP only: a token there is refused by name and leaves nothing behind.
func TestAdmittingAnXRPLTokenIsRefusedByName(t *testing.T) {
	db := testutilDB(t)
	network := xrplNetwork(t, db)
	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: network, Standard: "xrpl_issued", Contract: "USD", Coin: "xrp",
		Describer: testutil.TokenContract{}, Operator: "listing@example.com", Reason: "merchant asked for it",
	})
	if err == nil || !strings.Contains(err.Error(), "XRPL holds XRP only") {
		t.Fatalf("admitting an XRPL token = %v, want it refused by name", err)
	}
	var listed int64
	if err := db.Raw(`SELECT count(*) FROM chain_assets WHERE blockchain_id = ?`, network).Scan(&listed).Error; err != nil {
		t.Fatal(err)
	}
	if listed != 1 {
		t.Fatalf("the network lists %d assets, want XRP alone", listed)
	}
}
