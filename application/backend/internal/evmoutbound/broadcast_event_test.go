package evmoutbound

import (
	"encoding/json"
	"reflect"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One payout.broadcast, the lifecycle trigger's, however often a lost commit acknowledgement replays it: getPayout's
// names, the network's and the asset's codes beside their ids, no lane ids.
func TestTheBroadcastEventHasTheLifecycleShapeAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		for call := 1; call <= 2; call++ {
			if err := store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
				t.Fatalf("accept the broadcast as the runtime role (call %d): %v", call, err)
			}
		}
	})

	var rows []struct {
		Payload   string `gorm:"column:payload"`
		NetworkID string `gorm:"column:network_id"`
		Network   string `gorm:"column:network"`
		AssetID   string `gorm:"column:asset_id"`
		Asset     string `gorm:"column:asset"`
		Amount    string `gorm:"column:amount"`
		Reference string `gorm:"column:external_id"`
	}
	if err := fixture.db.Raw(`
		SELECT event.payload::text AS payload, withdrawal.blockchain_id::text AS network_id, chain.code AS network,
		       withdrawal.chain_asset_id::text AS asset_id, coin.code AS asset, withdrawal.amount::text AS amount,
		       withdrawal.external_id
		  FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
		  JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE event.aggregate_id = ? AND event.event_type = 'payout.broadcast'
	`, fixture.prepared.WithdrawalID.String()).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("%d payout.broadcast events, want exactly one", len(rows))
	}
	row := rows[0]
	var got map[string]any
	if err := json.Unmarshal([]byte(row.Payload), &got); err != nil {
		t.Fatalf("no decodable payout.broadcast event: %v (%q)", err, row.Payload)
	}
	want := map[string]any{
		"payout_id":   fixture.prepared.WithdrawalID.String(),
		"network_id":  row.NetworkID,
		"network":     row.Network,
		"asset_id":    row.AssetID,
		"asset":       row.Asset,
		"amount":      row.Amount,
		"status":      "broadcast",
		"tx_hash":     fixture.prepared.TxHash,
		"external_id": row.Reference,
	}
	if row.Amount == "" || row.Network == "" || row.Asset == "" || row.Reference == "" ||
		!reflect.DeepEqual(got, want) {
		t.Fatalf("payout.broadcast data = %v, want %v", got, want)
	}
}
