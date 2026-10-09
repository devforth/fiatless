package testutil

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/webhooks"
)

// The "type/status" a merchant ends at under payments.md's rule, over each order: oldest first, newest first, each
// redelivered in full and each followed by the oldest event again. It keeps occurred_at to the millisecond, as a
// JavaScript Date does.
func MerchantEndStates(t *testing.T, db *gorm.DB, aggregateType, aggregateID string) []string {
	t.Helper()
	var rows []struct {
		ID            uuid.UUID `gorm:"column:id"`
		EventType     string    `gorm:"column:event_type"`
		SchemaVersion int       `gorm:"column:schema_version"`
		OccurredAt    time.Time `gorm:"column:occurred_at"`
		Payload       string    `gorm:"column:payload"`
	}
	if err := db.Raw(`
		SELECT id, event_type, schema_version, occurred_at, payload::text AS payload
		  FROM outbox_events WHERE aggregate_type = ? AND aggregate_id = ?
		 ORDER BY occurred_at, id`, aggregateType, aggregateID).Scan(&rows).Error; err != nil {
		t.Fatalf("load the %s %s events: %v", aggregateType, aggregateID, err)
	}
	if len(rows) == 0 {
		t.Fatalf("the %s %s has no events", aggregateType, aggregateID)
	}
	type delivered struct {
		Type       string    `json:"type"`
		OccurredAt time.Time `json:"occurred_at"`
		Data       struct {
			Status     string `json:"status"`
			Generation int64  `json:"canonicality_generation"`
		} `json:"data"`
	}
	oldestFirst := make([]delivered, 0, len(rows))
	for _, row := range rows {
		body, err := webhooks.EnvelopeBody(webhooks.Claim{
			EventID: row.ID, EventType: row.EventType, AggregateType: aggregateType, AggregateID: aggregateID,
			SchemaVersion: row.SchemaVersion, OccurredAt: row.OccurredAt, Payload: []byte(row.Payload),
		})
		var event delivered
		if err == nil {
			err = json.Unmarshal(body, &event)
		}
		if err != nil {
			t.Fatalf("read the %s event as delivered: %v", row.EventType, err)
		}
		event.OccurredAt = event.OccurredAt.Truncate(time.Millisecond)
		oldestFirst = append(oldestFirst, event)
	}
	newestFirst := make([]delivered, len(oldestFirst))
	for index, event := range oldestFirst {
		newestFirst[len(oldestFirst)-1-index] = event
	}
	newer := func(event, last delivered) bool {
		if event.Data.Generation != last.Data.Generation {
			return event.Data.Generation > last.Data.Generation
		}
		return event.OccurredAt.After(last.OccurredAt)
	}
	seen := map[string]bool{}
	for _, order := range [][]delivered{oldestFirst, newestFirst} {
		redelivered := append(append([]delivered{}, order...), order...)
		olderAgain := append(append([]delivered{}, order...), oldestFirst[0])
		for _, deliveries := range [][]delivered{order, redelivered, olderAgain} {
			last := deliveries[0]
			for _, event := range deliveries[1:] {
				if newer(event, last) {
					last = event
				}
			}
			seen[last.Type+"/"+last.Data.Status] = true
		}
	}
	states := make([]string, 0, len(seen))
	for state := range seen {
		states = append(states, state)
	}
	sort.Strings(states)
	return states
}
