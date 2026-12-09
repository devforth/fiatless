package webhooks_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

// L26-19: the periodic restore test's api needs a webhook key on mainnet, and the copy holds the merchants' endpoints
// and undelivered events. The runbook's statement disables them first, so the test api calls no merchant.
func TestTheRestoreTestCopyCallsNoMerchant(t *testing.T) {
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/run/backups-and-recovery.md")
	if err != nil {
		t.Fatal(err)
	}
	_, statement, found := strings.Cut(string(runbook), "(`UPDATE webhook_endpoints")
	statement, _, closed := strings.Cut(statement, "`)")
	if !found || !closed {
		t.Fatal("the restore test in the runbook disables no webhook endpoint")
	}
	db := testutil.NewPostgresDB(t)
	endpoint := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (?, 'https://merchant.example/hook')`,
		endpoint)
	emit := func() {
		id := uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
			                           payload, occurred_at, created_at)
			VALUES (?, ?, 'payout.confirmed', 'withdrawal', ?, '{"fixture": true}', now(), now())`,
			id, "test:"+id.String(), id.String())
	}
	store, err := webhooks.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// One event the old database had fanned out and not delivered, one it had not fanned out.
	emit()
	if published, err := store.FanOut(ctx, 10); err != nil || published != 1 {
		t.Fatalf("fan out the first event: %d, %v", published, err)
	}
	emit()

	testutil.MustExec(t, db, "UPDATE webhook_endpoints"+statement)
	if endpoints, err := store.ActiveEndpoints(ctx); err != nil || len(endpoints) != 0 {
		t.Fatalf("after the runbook's statement %v are active (%v)", endpoints, err)
	}
	if _, err := store.FanOut(ctx, 10); err != nil {
		t.Fatal(err)
	}
	claims, err := store.ClaimDue(ctx, time.Minute, endpoint, 10)
	var deliveries int64
	if countErr := db.Raw(`SELECT count(*) FROM webhook_deliveries`).Scan(&deliveries).Error; err != nil ||
		countErr != nil || len(claims) != 0 || deliveries != 1 {
		t.Fatalf("the disabled copy claimed %d deliveries and holds %d (%v, %v), want none claimed and the one it had",
			len(claims), deliveries, err, countErr)
	}
}
