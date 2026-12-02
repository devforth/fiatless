package confirmationworker

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/webhooks"
)

// A marshalled time drops its fraction's trailing zeros, so two events' own times differ by a byte or more.
var marshalledTime = regexp.MustCompile(`"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]\d\d:\d\d)"`)

// The bytes one transaction.confirmed delivers when its payment names this many more customers, as sent and signed,
// each time counted at its full width.
func confirmedEventBytes(t *testing.T, customers int, reference string) int {
	t.Helper()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	var eventID uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM chain_events WHERE chain_transaction_id = ?`,
		fixture.transactionID).Row().Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	// 34-character addresses and 9-character amounts, as a Tron USDT payment's.
	mustExec(t, fixture.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5('wallet' || n)::uuid, 'T' || left(md5('address' || n), 33), ?, n + 10,
		       'm/44''/195''/0''/0/' || (n + 10), now(), now()
		  FROM generate_series(1, ?) AS n`, fixture.metaID, customers)
	mustExec(t, fixture.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) SELECT md5('deposit' || n)::uuid, ?, md5('wallet' || n)::uuid,
		         CASE WHEN ? = '' THEN md5('reference' || n)::uuid::text ELSE lpad(n::text, 3, '0') || ? END,
		         'tron_base58check', 'tron_base58check', 'T' || left(md5('address' || n), 33), 'active', NULL, now(),
		         'webhook-size-test'
		    FROM generate_series(1, ?) AS n`, fixture.blockchainID, reference, reference, customers)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) SELECT md5('effect' || n)::uuid, ?, ?, 'deposit:T' || left(md5('address' || n), 33), n + 10, ?,
		         md5('wallet' || n)::uuid, 'T' || left(md5('address' || n), 33), 12.345678::numeric, '12345678',
		         'balance_delta'
		    FROM generate_series(1, ?) AS n`, fixture.blockchainID, eventID, fixture.assetID, customers)
	confirmThroughTheLateClaim(t, fixture)
	var event struct {
		ID         uuid.UUID `gorm:"column:id"`
		OccurredAt time.Time `gorm:"column:occurred_at"`
		Payload    string    `gorm:"column:payload"`
	}
	if err := fixture.db.Raw(`
		SELECT id, occurred_at, payload::text AS payload FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'
	`, fixture.transactionID.String()).Scan(&event).Error; err != nil || event.ID == uuid.Nil {
		t.Fatalf("no transaction.confirmed: %v", err)
	}
	body, err := webhooks.EnvelopeBody(webhooks.Claim{
		EventID: event.ID, EventType: "transaction.confirmed", AggregateType: "chain_transaction",
		AggregateID: fixture.transactionID.String(), OccurredAt: event.OccurredAt,
		Payload: []byte(event.Payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	if named := strings.Count(string(body), `"wallet_id"`); named != customers+1 {
		t.Fatalf("the event names %d customers, want %d", named, customers+1)
	}
	if marshalledTime.Find(body) == nil {
		t.Fatal("the event spells no time in the form the width fix reads")
	}
	return len(marshalledTime.ReplaceAllLiteral(body, []byte(`"2006-01-02T15:04:05.999999999+00:00"`)))
}

// webhooks/index.md and the webhook spec: a customer paid in one asset adds about 200 bytes with a 36-character
// external_id and up to 1.7 KB with one of 255 characters, so a payment's event grows with the customers it pays.
func TestATransactionConfirmedWeighsWhatTheWebhookDocsSay(t *testing.T) {
	t.Parallel()
	const customers = 400
	one := confirmedEventBytes(t, 0, "")
	for _, c := range []struct {
		name, reference string
		atMost          int
	}{
		{"a 36-character external_id", "", 200},
		// Each < arrives as <: six bytes, the most JSON spells one character in.
		{"an external_id of 255 characters", strings.Repeat("<", 252), 1700},
	} {
		t.Run(c.name, func(t *testing.T) {
			many := confirmedEventBytes(t, customers, c.reference)
			perCustomer := float64(many-one) / customers
			t.Logf("%d bytes with one customer, %d with %d more: %.1f bytes a customer", one, many, customers,
				perCustomer)
			if perCustomer > float64(c.atMost) {
				t.Errorf("%.1f bytes a customer, over the documented %d", perCustomer, c.atMost)
			}
		})
	}
}
