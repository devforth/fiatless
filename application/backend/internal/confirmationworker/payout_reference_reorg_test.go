package confirmationworker

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The reorg events a worker builds itself name the merchant's reference, as the lifecycle events do.
func TestAPayoutsReorgEventsNameItsReference(t *testing.T) {
	t.Parallel()
	orphan := seedSettledTronLane(t, false)
	testutil.WithTriggersDisabled(t, orphan.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawals SET external_id = 'payout-4711' WHERE id = ?`, orphan.withdrawalID)
	})
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	resolveCanonicalReappearance(t, orphan)

	var named []string
	if err := orphan.db.Raw(`
		SELECT event_type FROM outbox_events
		 WHERE aggregate_id = ? AND event_type IN ('payout.reorg_detected', 'payout.reorg_resolved')
		   AND payload ->> 'external_id' = 'payout-4711'
		 ORDER BY event_type`, orphan.withdrawalID.String()).Scan(&named).Error; err != nil {
		t.Fatal(err)
	}
	if len(named) != 2 {
		t.Fatalf("reorg events naming the reference = %v, want reorg_detected and reorg_resolved", named)
	}
}
