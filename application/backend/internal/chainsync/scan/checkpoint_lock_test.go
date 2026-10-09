package scan

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// What a money lane holds while it acts on the checkpoint.
func holdCheckpointKeyShare(t *testing.T, fixture scannerFixture) *gorm.DB {
	t.Helper()
	reader := fixture.db.Begin()
	if reader.Error != nil {
		t.Fatal(reader.Error)
	}
	t.Cleanup(func() { reader.Rollback() })
	if err := reader.Exec(`SELECT id FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ? FOR KEY SHARE`,
		fixture.blockchainID, testStream).Error; err != nil {
		t.Fatal(err)
	}
	return reader
}

func checkpointHealthy(t *testing.T, fixture scannerFixture) bool {
	t.Helper()
	var healthy bool
	if err := fixture.db.Raw(`
		SELECT EXISTS (SELECT 1 FROM chain_sync_checkpoints AS checkpoint
		                WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ? AND `+sqlfrag.HealthyCheckpoint+`)`,
		fixture.blockchainID, testStream).Scan(&healthy).Error; err != nil {
		t.Fatal(err)
	}
	return healthy
}

// A new head for the fixture's network: count of confirmations required.
func requireConfirmations(t *testing.T, fixture scannerFixture, count int64) {
	t.Helper()
	var head models.ConfirmationPolicyHead
	if err := fixture.db.First(&head, "blockchain_id = ?", fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	version := head.PolicyVersion + 1
	if err := fixture.db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: head.PolicyID, BlockchainID: fixture.blockchainID, Version: version,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &count,
		CreatedBy: "evm-live-test", ChangeReason: "test policy", CreatedAt: now, ActivatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Model(&models.ConfirmationPolicyHead{}).Where("blockchain_id = ?", fixture.blockchainID).
		Updates(map[string]any{"policy_version": version, "activated_at": now, "updated_at": now}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestAScannerStepAddsABlockWithoutWaitingForAKeyShareReader(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.source.setBlock(emptyBlock(2, testHash(2), testHash(1)))
	fixture.source.setHeads(2, testHash(2))
	reader := holdCheckpointKeyShare(t, fixture)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	added, err := fixture.scanner.RunOnce(ctx)
	if err != nil || added.Outcome != OutcomeBlock || added.NextPosition != 3 {
		t.Fatalf("the step adding block 2 under a reader's key-share lock = %+v, %v", added, err)
	}
	if err := reader.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

// Inside the confirmation count a fork never reaches the block a lane acts at. The scanner's reorg fence waits for
// the reader already acting, so neither it nor the rewind behind it lands under the reader, and the rewind stamps
// after the reader's writes.
func TestAReorgFenceWaitsForAReaderAlreadyActing(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	requireConfirmations(t, fixture, 4)
	parent := testHash(1)
	for position := uint64(2); position <= 7; position++ {
		fixture.source.setBlock(emptyBlock(position, testHash(int(position)), parent))
		parent = testHash(int(position))
	}
	// The node is two blocks ahead of the scanner's block 7: inside the count of four.
	fixture.source.setBlock(emptyBlock(8, testHash(8), parent))
	fixture.source.setBlock(emptyBlock(9, testHash(9), testHash(8)))
	fixture.source.setHeads(9, testHash(9))
	for range 6 {
		if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.NextPosition != 8 || *checkpoint.ScannerLag != 2 ||
		!checkpointHealthy(t, fixture) {
		t.Fatalf("two blocks behind under a count of four should be healthy: %+v", checkpoint)
	}

	// The node replaces block 7: a fork of depth one.
	fixture.source.setBlock(emptyBlock(7, testHash(70), testHash(6)))
	fixture.source.setBlock(emptyBlock(8, testHash(80), testHash(70)))
	fixture.source.setBlock(emptyBlock(9, testHash(90), testHash(80)))
	fixture.source.setHeads(9, testHash(90))
	reader := holdCheckpointKeyShare(t, fixture)
	type outcome struct {
		result Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := fixture.scanner.RunOnce(context.Background())
		done <- outcome{result, err}
	}()
	waitForCheckpointLock(t, fixture, done)
	if checkpoint := fixture.checkpoint(t); checkpoint.ScannerStale || !checkpointHealthy(t, fixture) {
		t.Fatalf("the reorg fence landed under the reader's key-share lock: %+v", checkpoint)
	}
	var orphaned int64
	if err := fixture.db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND block_hash = ? AND status = 'orphaned'", fixture.blockchainID, testHash(7)).
		Count(&orphaned).Error; err != nil || orphaned != 0 {
		t.Fatalf("the rewind orphaned block 7 under the reader's lock: %d, %v", orphaned, err)
	}
	if err := reader.Commit().Error; err != nil {
		t.Fatal(err)
	}
	rewound := <-done
	if rewound.err != nil || rewound.result.Outcome != OutcomeRewound || rewound.result.NextPosition != 7 {
		t.Fatalf("rewind after the reader = %+v, %v", rewound.result, rewound.err)
	}
	checkpoint := fixture.checkpoint(t)
	if !checkpointHealthy(t, fixture) || *checkpoint.ScannerLag != 3 {
		t.Fatalf("three blocks behind under a count of four after the rewind should be healthy: %+v", checkpoint)
	}
	// The block a lane acts at, next minus the count, is below the fork and still canonical.
	var reference models.ChainBlock
	if err := fixture.db.First(&reference, "blockchain_id = ? AND position = ?", fixture.blockchainID,
		checkpoint.NextPosition-4).Error; err != nil || reference.Status != models.ChainBlockStatusCanonical {
		t.Fatalf("the confirmed reference block = %+v, %v", reference, err)
	}
}

// Polls until a backend waits on the checkpoint's row lock; a sleep could fire before the wait begins.
func waitForCheckpointLock[T any](t *testing.T, fixture scannerFixture, done <-chan T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the scanner finished without waiting for the reader's key-share lock")
		default:
		}
		var waiting int64
		if err := fixture.db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM chain_sync_checkpoints%'`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the scanner never waited on the checkpoint")
}
