package treasurycustody

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"
)

const (
	rootTreasury = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	newTreasury  = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
)

func (n *totalsNetwork) readingCount(t *testing.T) int64 {
	t.Helper()
	var rows int64
	if err := n.db.Raw(`SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?`, n.network).
		Row().Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (n *totalsNetwork) read(ctx context.Context, db *gorm.DB, treasury string) error {
	return Record(ctx, db, Reading{BlockchainID: n.network, ChainAssetID: n.native, Position: 7, Source: SourceNode,
		TreasuryBalance: "100", Treasury: treasury})
}

// A reading lands only while the address it read is the network's treasury; one that names none is the caller's.
func TestAReadingOfAnAddressThatIsNoLongerTheTreasuryIsDropped(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", rootTreasury, []string{"TPL66VK2gCXNCD7EJg9pgJRfqcRazjhUZY"},
		"TJCnKsPa7y5okkXvQAidZBzqx3QyQ6sxMW", 1)
	ctx := context.Background()
	if err := n.read(ctx, n.db, newTreasury); err != nil || n.readingCount(t) != 0 {
		t.Fatalf("another address's reading = %v, rows %d; want none kept", err, n.readingCount(t))
	}
	if err := n.read(ctx, n.db, rootTreasury); err != nil || n.readingCount(t) != 1 {
		t.Fatalf("the treasury's reading = %v, rows %d; want it kept", err, n.readingCount(t))
	}
}

// A re-bind holds the root's row while it moves it: a reading of the old treasury waits for the commit, then lands
// nowhere, so the new treasury never shows what the old one holds.
func TestAReadingRacingARebindWaitsAndLandsNowhere(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", rootTreasury, []string{"TPL66VK2gCXNCD7EJg9pgJRfqcRazjhUZY"},
		"TJCnKsPa7y5okkXvQAidZBzqx3QyQ6sxMW", 2)
	ctx := context.Background()
	rebind := n.db.Begin()
	if err := rebind.Exec(`UPDATE wallet_meta SET main_wallet = ? WHERE id = ?`, newTreasury, n.meta).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- n.read(ctx, n.db, rootTreasury) }()
	// The reading is waiting on the root's lock before the re-bind commits.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := n.db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%treasury_custody%'`).
			Row().Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the reading finished (%v) without waiting for the re-bind", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the reading never waited for the re-bind's lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := rebind.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || n.readingCount(t) != 0 {
		t.Fatalf("the old treasury's reading = %v, rows %d; want none kept", err, n.readingCount(t))
	}
}
