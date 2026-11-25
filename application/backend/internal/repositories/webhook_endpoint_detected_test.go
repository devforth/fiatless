package repositories_test

import (
	"testing"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// A new endpoint receives transaction.detected unless it says no; the same URL again sets the choice it sends and
// keeps the stored one when it sends none.
func TestRegisteringAnEndpointAgainSetsItsDetectionChoice(t *testing.T) {
	t.Parallel()
	store := newExternalStore(t, testutil.NewPostgresDB(t))
	register := func(url string, detected *bool) repositories.WebhookEndpointRecord {
		t.Helper()
		record, _, err := store.RegisterWebhookEndpoint(t.Context(), repositories.RegisterWebhookEndpointParams{
			URL: url, RegisteredBy: "detected-test", TransactionDetected: detected,
		})
		if err != nil {
			t.Fatalf("register %s: %v", url, err)
		}
		return record
	}
	if record := register("https://merchant.example.com/default", nil); !record.TransactionDetected {
		t.Fatal("a new endpoint that said nothing does not receive transaction.detected")
	}
	quiet := register("https://merchant.example.com/quiet", new(false))
	if quiet.TransactionDetected {
		t.Fatal("an endpoint registered without transaction.detected receives it")
	}
	if again := register("https://merchant.example.com/quiet", nil); again.ID != quiet.ID || again.TransactionDetected {
		t.Fatalf("registering again with no choice changed it: %+v", again)
	}
	if again := register("https://merchant.example.com/quiet", new(true)); again.ID != quiet.ID ||
		!again.TransactionDetected || !again.UpdatedAt.After(quiet.UpdatedAt) {
		t.Fatalf("registering again with transaction.detected did not set it: %+v", again)
	}
	listed, err := store.ListWebhookEndpoints(t.Context(), repositories.WebhookEndpointListQuery{Limit: 10})
	if err != nil || len(listed) != 2 || !listed[0].TransactionDetected || !listed[1].TransactionDetected {
		t.Fatalf("listed %+v (err %v), want both endpoints receiving transaction.detected", listed, err)
	}
}
