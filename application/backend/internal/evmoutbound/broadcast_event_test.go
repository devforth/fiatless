package evmoutbound

import (
	"encoding/json"
	"reflect"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// One withdrawal.broadcast on every network: the lifecycle trigger's data, amounts in, lane ids out.
func TestTheBroadcastEventHasTheLifecycleShapeAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		// The second call is the replay a lost commit acknowledgement causes.
		for call := 1; call <= 2; call++ {
			if err := store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
				t.Fatalf("accept the broadcast as the runtime role (call %d): %v", call, err)
			}
		}
	})

	var row struct {
		Payload   string `gorm:"column:payload"`
		NetworkID string `gorm:"column:network_id"`
		AssetID   string `gorm:"column:asset_id"`
		RawAmount string `gorm:"column:raw_amount"`
	}
	if err := fixture.db.Raw(`
		SELECT event.payload::text AS payload, withdrawal.blockchain_id::text AS network_id,
		       withdrawal.chain_asset_id::text AS asset_id, withdrawal.raw_amount
		  FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE event.deduplication_key = ?
	`, withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(row.Payload), &got); err != nil {
		t.Fatalf("no decodable withdrawal.broadcast event: %v (%q)", err, row.Payload)
	}
	want := map[string]any{
		"withdrawal_id": fixture.prepared.WithdrawalID.String(),
		"network_id":    row.NetworkID,
		"status":        "broadcast",
		"tx_hash":       fixture.prepared.TxHash,
		"amounts":       []any{map[string]any{"asset_id": row.AssetID, "amount": row.RawAmount}},
	}
	if row.RawAmount == "" || !reflect.DeepEqual(got, want) {
		t.Fatalf("withdrawal.broadcast data = %v, want %v", got, want)
	}
}
