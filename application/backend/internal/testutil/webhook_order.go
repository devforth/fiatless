package testutil

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

type storedEvent struct {
	ID               uuid.UUID `gorm:"column:id"`
	DeduplicationKey string    `gorm:"column:deduplication_key"`
	EventType        string    `gorm:"column:event_type"`
	AggregateType    string    `gorm:"column:aggregate_type"`
	AggregateID      string    `gorm:"column:aggregate_id"`
	OccurredAt       time.Time `gorm:"column:occurred_at"`
	Payload          string    `gorm:"column:payload"`
}

// An event as a merchant reads the delivered body, keeping occurred_at to the millisecond as a JavaScript Date does.
type delivered struct {
	Type       string    `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
	Data       struct {
		Status     string `json:"status"`
		Generation int64  `json:"generation"`
	} `json:"data"`
}

func deliveredAs(row storedEvent) (delivered, error) {
	body, err := webhooks.EnvelopeBody(webhooks.Claim{
		EventID: row.ID, EventType: row.EventType, AggregateType: row.AggregateType, AggregateID: row.AggregateID,
		OccurredAt: row.OccurredAt, Payload: []byte(row.Payload),
	})
	var event delivered
	if err == nil {
		err = json.Unmarshal(body, &event)
	}
	event.OccurredAt = event.OccurredAt.Truncate(time.Millisecond)
	return event, err
}

// The "type/status" ends of payments.md's rule (generation, then occurred_at; payouts carry no generation,
// so payouts.md's) over every delivery order, redeliveries included: an order ends at the first it delivers of the
// events nothing is newer than, so exactly at those.
func merchantEnds(events []delivered) []string {
	newer := func(event, last delivered) bool {
		if event.Data.Generation != last.Data.Generation {
			return event.Data.Generation > last.Data.Generation
		}
		return event.OccurredAt.After(last.OccurredAt)
	}
	seen := map[string]bool{}
	for _, event := range events {
		newest := true
		for _, other := range events {
			if newer(other, event) {
				newest = false
				break
			}
		}
		if newest {
			seen[event.Type+"/"+event.Data.Status] = true
		}
	}
	states := make([]string, 0, len(seen))
	for state := range seen {
		states = append(states, state)
	}
	sort.Strings(states)
	return states
}

// The "type/status" a millisecond merchant applying payments.md's rule can end at, over every delivery order.
func MerchantEndStates(t *testing.T, db *gorm.DB, aggregateType, aggregateID string) []string {
	t.Helper()
	var rows []storedEvent
	if err := db.Raw(`
		SELECT id, deduplication_key, event_type, aggregate_type, aggregate_id, occurred_at,
		       payload::text AS payload
		  FROM outbox_events WHERE aggregate_type = ? AND aggregate_id = ?`, aggregateType, aggregateID).
		Scan(&rows).Error; err != nil {
		t.Fatalf("load the %s %s events: %v", aggregateType, aggregateID, err)
	}
	if len(rows) == 0 {
		t.Fatalf("the %s %s has no events", aggregateType, aggregateID)
	}
	events := make([]delivered, 0, len(rows))
	for _, row := range rows {
		event, err := deliveredAs(row)
		if err != nil {
			t.Fatalf("read the %s event as delivered: %v", row.EventType, err)
		}
		events = append(events, event)
	}
	return merchantEnds(events)
}

// A sweep or a gas top-up is no merchant's, whatever path wrote what a test left: no withdrawal event names one, and
// its transaction never reads as a payout's. The same exemptions as the payout check: a test's own rows and fixtures.
func checkInternalMovesQuiet(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	var kinds bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('public.withdrawals')
		AND attname = 'kind' AND NOT attisdropped)`).Scan(&kinds).Error; err != nil || !kinds {
		if err != nil {
			tb.Errorf("internal move check: %v", err)
		}
		return
	}
	var leaks []string
	if err := db.Raw(`
		SELECT moved.kind || ' ' || moved.id || ': ' || event.event_type
		  FROM outbox_events AS event
		  JOIN withdrawals AS moved ON moved.id::text = event.aggregate_id
		 WHERE event.aggregate_type = 'withdrawal' AND moved.kind <> 'payout'
		   AND event.deduplication_key NOT LIKE 'test:%' AND event.payload ->> 'fixture' IS DISTINCT FROM 'true'
		UNION ALL
		SELECT moved.kind || ' ' || moved.id || ': the withdrawal role of ' || landed.tx_hash
		  FROM withdrawals AS moved
		  JOIN signed_transaction_intents AS intent ON intent.withdrawal_id = moved.id
		  JOIN chain_transactions AS landed
		    ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
		  JOIN ledger_chain_transaction_roles AS role ON role.chain_transaction_id = landed.id AND role.role = 'withdrawal'
		 WHERE moved.kind <> 'payout'`).Scan(&leaks).Error; err != nil {
		tb.Errorf("internal move check: %v", err)
		return
	}
	for _, leak := range leaks {
		tb.Errorf("an internal move reached a merchant: %s", leak)
	}
}

// Runs after every DB test, over each payout a writer left: payouts.md's rule ends at one event in every delivery
// order, and at the final status getPayout shows, unless at a reorg_detected whose case ended with no event.
func CheckPayoutEvents(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	// A test that leaves an older schema behind has nothing this check reads.
	var present bool
	if err := db.Raw(`SELECT to_regclass('public.outbox_events') IS NOT NULL AND
		to_regclass('public.withdrawals') IS NOT NULL AND EXISTS (
		    SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('public.outbound_canonical_reorg_cases')
		       AND attname = 'superseded_reason_code' AND NOT attisdropped)`).Scan(&present).Error; err != nil {
		tb.Errorf("payout event check: %v", err)
		return
	}
	if !present {
		return
	}
	checkInternalMovesQuiet(tb, db)
	var rows []struct {
		ID               uuid.UUID `gorm:"column:id"`
		DeduplicationKey string    `gorm:"column:deduplication_key"`
		EventType        string    `gorm:"column:event_type"`
		AggregateID      string    `gorm:"column:aggregate_id"`
		OccurredAt       time.Time `gorm:"column:occurred_at"`
		Payload          string    `gorm:"column:payload"`
		Status           string    `gorm:"column:status"`
		Open             bool      `gorm:"column:open"`
		Superseded       bool      `gorm:"column:superseded"`
	}
	if err := db.Raw(`
		SELECT event.id, event.deduplication_key, event.event_type, event.aggregate_id,
		       event.occurred_at, event.payload::text AS payload, withdrawal.status,
		       EXISTS (SELECT 1 FROM outbound_canonical_reorg_cases AS reorg_case
		                WHERE reorg_case.withdrawal_id = withdrawal.id AND reorg_case.status <> 'resolved') AS open,
		       EXISTS (SELECT 1 FROM outbound_canonical_reorg_cases AS reorg_case
		                WHERE reorg_case.withdrawal_id = withdrawal.id
		                  AND reorg_case.superseded_reason_code IS NOT NULL) AS superseded
		  FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE event.aggregate_type = 'withdrawal'`).Scan(&rows).Error; err != nil {
		tb.Errorf("payout event check: %v", err)
		return
	}
	type payout struct {
		events     []delivered
		status     string
		superseded bool
	}
	payouts := map[string]*payout{}
	for _, row := range rows {
		// The same exemptions as CheckWebhookEvents: a test's own rows and fixture payloads.
		var data map[string]any
		if strings.HasPrefix(row.DeduplicationKey, "test:") ||
			json.Unmarshal([]byte(row.Payload), &data) == nil && data["fixture"] == true {
			continue
		}
		event, err := deliveredAs(storedEvent{
			ID: row.ID, EventType: row.EventType, AggregateType: "withdrawal", AggregateID: row.AggregateID,
			OccurredAt: row.OccurredAt, Payload: row.Payload,
		})
		if err != nil {
			tb.Errorf("payout %s: read the %s event as delivered: %v", row.AggregateID, row.EventType, err)
			continue
		}
		found := payouts[row.AggregateID]
		if found == nil {
			found = &payout{status: row.Status, superseded: row.Superseded}
			if row.Open {
				found.status = "reorged"
			}
			payouts[row.AggregateID] = found
		}
		found.events = append(found.events, event)
	}
	for id, found := range payouts {
		ends := merchantEnds(found.events)
		if len(ends) != 1 {
			tb.Errorf("payout %s: a millisecond merchant applying payouts.md's rule ends at %v by delivery order",
				id, ends)
			continue
		}
		end, final := ends[0], found.status == "confirmed" || found.status == "failed"
		if final && !strings.HasSuffix(end, "/"+found.status) &&
			!(found.superseded && end == "payout.reorg_detected/reorged") {
			tb.Errorf("payout %s: getPayout shows %s, but a merchant applying payouts.md's rule ends at %s",
				id, found.status, end)
		}
	}
}

// The credit's events are its wallet.deposit_credited and exactly one wallet.deposit_credit_reversed, with the credit's
// body, the reason and the transaction that repeated it (null for an operator's); a merchant ends at the reversal.
func CreditReversedOnce(t *testing.T, db *gorm.DB, creditID uuid.UUID, reason string, transactionID *uuid.UUID) {
	t.Helper()
	var rows []struct{ EventType, Payload string }
	if err := db.Raw(`SELECT event_type, payload::text AS payload FROM outbox_events WHERE payload->>'credit_id' = ?
		ORDER BY occurred_at, event_type`, creditID.String()).Scan(&rows).Error; err != nil {
		t.Fatalf("read the credit's events: %v", err)
	}
	if len(rows) != 2 || rows[0].EventType != "wallet.deposit_credited" ||
		rows[1].EventType != "wallet.deposit_credit_reversed" {
		t.Fatalf("credit %s has the events %+v, want its credit and one reversal after it", creditID, rows)
	}
	var credited, reversed map[string]any
	if json.Unmarshal([]byte(rows[0].Payload), &credited) != nil || json.Unmarshal([]byte(rows[1].Payload), &reversed) != nil {
		t.Fatalf("the credit's events are not JSON: %+v", rows)
	}
	var named any
	if transactionID != nil {
		named = transactionID.String()
	}
	if reversed["reason"] != reason || reversed["transaction_id"] != named {
		t.Fatalf("the reversal names %v and %v, want %s and %v", reversed["reason"], reversed["transaction_id"], reason, named)
	}
	delete(reversed, "reason")
	delete(reversed, "transaction_id")
	if body, want := mustJSON(t, reversed), mustJSON(t, credited); body != want {
		t.Fatalf("the reversal's body is %s, want the credit's %s", body, want)
	}
	if ends := MerchantEndStates(t, db, "deposit_wallet", credited["wallet_id"].(string)); len(ends) != 1 ||
		ends[0] != "wallet.deposit_credit_reversed/" {
		t.Fatalf("a merchant ends at %v, want the reversal", ends)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
