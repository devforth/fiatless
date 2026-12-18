package rates

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// The rates sources door overwrote changed_by and left no trail: each change now writes the key, before and after.
func TestEachSourceStateChangeWritesAnAuditRowNamingItsKey(t *testing.T) {
	store, owner, _ := rateSuspensionFixture(t)
	ctx := context.Background()
	if _, err := store.SetSourceState(ctx, "btc", "kraken", false, "price spike", "operator:rates-key", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSourceState(ctx, "btc", "kraken", true, "reviewed", "operator:other-key", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSourceState(ctx, "btc", "gemini", false, "unmapped", "operator:rates-key", nil); !errors.Is(err,
		ErrUnmappedProvider) {
		t.Fatalf("an unmapped provider = %v", err)
	}
	var rows []string
	if err := owner.Raw(`SELECT actor_id || ' ' || target_type || ' ' || target_id || ' ' ||
		       (before_state->>'enabled') || '/' || COALESCE(before_state->>'reason', 'null') || ' ' ||
		       (after_state->>'enabled') || '/' || (after_state->>'reason')
		  FROM audit_events WHERE action = 'rate_source.configure' ORDER BY occurred_at`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"operator:rates-key rate_source btc:kraken true/null false/price spike",
		"operator:other-key rate_source btc:kraken false/price spike true/reviewed",
	}; !slices.Equal(rows, want) {
		t.Fatalf("audit rows:\n%q\nwant:\n%q", rows, want)
	}
}
