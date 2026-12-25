package evmoutbound

import (
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every stored column of a payout, its nonce, its signature, its case and its first and last sends, as row.column text: "-"
// is null, and a row not stored has no columns. fenced_holds are the active ones under the signature's own fence.
func loadPayoutRows(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) map[string]string {
	t.Helper()
	var columns []struct{ Name, Value string }
	if err := db.Raw(`
		SELECT source.name || '.' || field.key AS name, COALESCE(field.value, '-') AS value
		  FROM withdrawals AS payout
		 CROSS JOIN LATERAL (
		       SELECT 'payout' AS name, to_jsonb(payout) AS stored
		       UNION ALL SELECT 'nonce', to_jsonb(allocation) FROM evm_nonce_allocations AS allocation
		                  WHERE allocation.withdrawal_id = payout.id
		       UNION ALL SELECT 'intent', to_jsonb(intent) FROM signed_transaction_intents AS intent
		                  WHERE intent.withdrawal_id = payout.id
		       UNION ALL SELECT 'case', to_jsonb(opened) FROM outbound_reconciliation_cases AS opened
		                  WHERE opened.withdrawal_id = payout.id
		       UNION ALL (SELECT 'first', to_jsonb(attempt) FROM outbound_broadcast_attempts AS attempt
		                   WHERE attempt.withdrawal_id = payout.id ORDER BY attempt_number LIMIT 1)
		       UNION ALL (SELECT 'last', to_jsonb(attempt) FROM outbound_broadcast_attempts AS attempt
		                   WHERE attempt.withdrawal_id = payout.id ORDER BY attempt_number DESC LIMIT 1)
		       UNION ALL SELECT 'count', jsonb_build_object(
		         'attempts', (SELECT count(*) FROM outbound_broadcast_attempts WHERE withdrawal_id = payout.id),
		         'cases', (SELECT count(*) FROM outbound_reconciliation_cases WHERE withdrawal_id = payout.id),
		         'intents', (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = payout.id),
		         'holds', (SELECT count(*) FROM withdrawal_reservations
		                    WHERE withdrawal_id = payout.id AND status = 'active'),
		         'fenced_holds', (SELECT count(*) FROM withdrawal_reservations AS hold
		                            JOIN signed_transaction_intents AS intent USING (withdrawal_id, withdrawal_fencing_token)
		                           WHERE hold.withdrawal_id = payout.id AND hold.status = 'active'
		                             AND hold.purpose IN ('principal', 'network_fee')),
		         'broadcast_events', (SELECT count(*) FROM outbox_events
		                               WHERE deduplication_key = 'withdrawal:' || payout.id || ':withdrawal.broadcast'),
		         'failed_events', (SELECT count(*) FROM outbox_events
		                            WHERE aggregate_id = payout.id::text AND event_type = 'payout.failed'))
		       ) AS source
		 CROSS JOIN LATERAL jsonb_each_text(source.stored) AS field
		 WHERE payout.id = ?`, withdrawalID).Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	rows := make(map[string]string, len(columns))
	for _, column := range columns {
		if _, twice := rows[column.Name]; twice {
			t.Fatalf("the payout has two rows with %s", column.Name)
		}
		rows[column.Name] = column.Value
	}
	return rows
}

// Compares the columns want names: "set" is any value but null, "=row.column" that column's value, and JSON compares as
// JSON.
func requirePayoutRows(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, when string, want map[string]string,
) map[string]string {
	t.Helper()
	rows := loadPayoutRows(t, db, withdrawalID)
	for name, value := range want {
		got, stored := rows[name]
		if other, ok := strings.CutPrefix(value, "="); ok {
			value = rows[other]
		}
		if !stored || got != value && (value != "set" || got == "-") &&
			(!strings.HasPrefix(value, "{") || !sameJSON(got, value)) {
			t.Errorf("%s: %s is %q (stored: %t), want %q", when, name, got, stored, value)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	return rows
}

func sameJSON(left, right string) bool {
	var leftValue, rightValue any
	return json.Unmarshal([]byte(left), &leftValue) == nil && json.Unmarshal([]byte(right), &rightValue) == nil &&
		reflect.DeepEqual(leftValue, rightValue)
}

// A bytea as to_jsonb spells it.
func storedBytes(value []byte) string { return `\x` + hex.EncodeToString(value) }
