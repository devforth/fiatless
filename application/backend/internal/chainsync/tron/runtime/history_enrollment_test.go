package runtime_test

import (
	"context"
	"strings"
	"testing"
	"time"

	core "fiatless/pkg/proto/tron/core"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	tronlive "fiatless/internal/chainsync/tron/live"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/historybackfill"
	historytron "fiatless/internal/historybackfill/tron"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// emptyDiscovery is a Tronscan that knows nothing about this address. It is the
// case worth composing against: a wallet with no history is exactly where "the
// lane worked and found nothing" and "the lane never ran" are indistinguishable
// from the outside.
//
// Total is zero alongside zero rows, which is the honest answer for an address
// with no transfers — and the only one the adapter's coverage check accepts as
// a finished walk.
type emptyDiscovery struct{}

func (emptyDiscovery) BlocksForAddress(
	context.Context, string, int, int,
) (historytron.DiscoveryPage, error) {
	return historytron.DiscoveryPage{Exhausted: true}, nil
}

func (emptyDiscovery) BlocksForToken(
	context.Context, string, string, int, int,
) (historytron.DiscoveryPage, error) {
	return historytron.DiscoveryPage{Exhausted: true}, nil
}

// TestTheHistoryTaskEnrollsAPreCutoverWallet is the reachability proof for the
// cutover half of Tron's history lane.
//
// A deposit address that already existed when this runtime was switched on is
// enrolled by nothing else. New allocations arrive through ActivationHook; a
// pre-cutover wallet has no allocation left to hook, so without the enrollment
// pass inside HistoryTask it stays at history_sync_status='pending' for the life
// of the deployment — and every consolidation query requires 'completed', so its
// balance is permanently unsweepable with no error anywhere.
//
// The bundle is provisioned for real and the task is the one Tasks would
// schedule, so this fails if the enrollment is dropped from the composition
// rather than only if the shared helper breaks.
func TestTheHistoryTaskEnrollsAPreCutoverWallet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	config := testConfig("tron-history-enrollment-test")
	config.CheckpointMaximumAge = time.Hour
	config.HistoryMaximumAttempts = 5
	config.History = historybackfill.DefaultConfig()
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
		HistoryDiscovery: emptyDiscovery{},
	}, config)
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	ctx := context.Background()
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}

	// The wallet exists BEFORE any history work: this is the pre-cutover shape.
	walletID := seedActiveTronWallet(t, db, blockchainID)
	seedTronHistoryCheckpoint(t, db, blockchainID)

	task := bundle.HistoryTask()
	if task == nil {
		t.Fatal("a provisioned runtime with a discovery source produced no history task")
	}
	for cycle := 0; cycle < 4; cycle++ {
		if err := task.Do(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		var jobs int64
		_ = db.Table("history_backfill_jobs").
			Where("deposit_wallet_id = ?", walletID).Count(&jobs).Error
		t.Fatalf("a pre-cutover wallet is still %q after four history cycles (jobs: %d); "+
			"every consolidation query requires 'completed'", deposit.HistorySyncStatus, jobs)
	}
}

// TestEnrollmentIsIdempotentAcrossRestarts. The task runs on a schedule and a
// replica restart re-runs it from the top. A second pass that enqueued a second
// stream would either collide on uq_history_backfill_job_generation and wedge
// the lane, or import the same range twice under two cursors.
func TestEnrollmentIsIdempotentAcrossRestarts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head: 1, blocks: nileChain(t),
		infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	config := testConfig("tron-history-restart-test")
	config.CheckpointMaximumAge = time.Hour
	config.HistoryMaximumAttempts = 5
	config.History = historybackfill.DefaultConfig()
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
		HistoryDiscovery: emptyDiscovery{},
	}, config)
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	ctx := context.Background()
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}
	walletID := seedActiveTronWallet(t, db, blockchainID)
	seedTronHistoryCheckpoint(t, db, blockchainID)

	task := bundle.HistoryTask()
	for cycle := 0; cycle < 8; cycle++ {
		if err := task.Do(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
	var jobs int64
	if err := db.Table("history_backfill_jobs").
		Where("deposit_wallet_id = ?", walletID).Count(&jobs).Error; err != nil {
		t.Fatalf("count history jobs: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("history jobs = %d after eight cycles, want exactly one; repeated "+
			"enrollment either collides on the generation key or double-imports", jobs)
	}
}

func seedActiveTronWallet(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	address := "TQ5NMqJjhpQGK7YJbESmJXNycVWtRdEtSV"
	addressType := "tron_base58"
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: address, BlockchainID: blockchainID,
	}).Error; err != nil {
		t.Fatalf("seed wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/195'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attached := walletID
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		BlockchainID: blockchainID, ExternalID: "tron-history-" + walletID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType,
		Address: &address, WalletID: &attached,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, CompletedAt: &now,
		RequestedBy: "tron-history-enrollment-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	// The requested asset is the one Provision seeded, at the revision it
	// activated: enrollment refuses a wallet whose assets sit on a superseded
	// revision, so reading it back is the only correct way to build this row.
	var asset struct {
		ID       uuid.UUID `gorm:"column:id"`
		Revision int64     `gorm:"column:registered_revision"`
	}
	if err := db.Raw(`
		SELECT id, registered_revision FROM chain_assets
		WHERE blockchain_id = ? AND asset_key = 'native'
	`, blockchainID).Scan(&asset).Error; err != nil || asset.ID == uuid.Nil {
		t.Fatalf("read the provisioned native asset: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: blockchainID,
		ChainAssetID: asset.ID, AllowlistRevision: asset.Revision, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed requested asset: %v", err)
	}
	return walletID
}

// seedTronHistoryCheckpoint makes the checkpoint Provision established look like
// one a healthy scanner has just written. Enrollment refuses a stale checkpoint,
// and a freshly provisioned one has never scanned.
func seedTronHistoryCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	hash := "0x1a00000000000000000000000000000000000000000000000000000000000000"
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		SET next_position = 2, last_block_hash = ?, observed_position = 1,
		    observed_hash = ?, node_heads_observed_at = ?, last_successful_scan_at = ?,
		    scanner_stale = false, scanner_lag = 0
		WHERE blockchain_id = ? AND stream = ?
	`, hash, hash, now, now, blockchainID, tronlive.Stream).Error; err != nil {
		t.Fatalf("make the Tron checkpoint healthy: %v", err)
	}
}

// TestTronHistoryTaskTimeoutMustOutlastAnAttempt is R1's ordering rule at the
// composition that owns Tron's number.
//
// The task Timeout cancels the context an attempt runs on. Tron shipped a 120s
// task deadline against the 10m default attempt timeout, so the deadline always
// won and killed the attempt in the one state that recorded nothing: the row
// kept its attempt_count, the lease expired, and the next replica repeated the
// same 120s forever while the wallet stayed at history_sync_status='pending' —
// which every consolidation query requires to be 'completed'.
func TestTronHistoryTaskTimeoutMustOutlastAnAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	compose := func(t *testing.T, taskTimeout time.Duration) (*tronruntime.Bundle, error) {
		t.Helper()
		config := testConfig("tron-history-timeout-test")
		config.CheckpointMaximumAge = time.Hour
		config.HistoryMaximumAttempts = 5
		config.History = historybackfill.DefaultConfig()
		config.History.WorkerID = "tron-history-timeout-" + uuid.NewString()
		config.HistoryTaskTimeout = taskTimeout
		bundle, err := tronruntime.New(db, &fakeNode{
			head:   1,
			blocks: nileChain(t),
			infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
		}, tronruntime.Network{
			BlockchainID: blockchainID, Reference: tronruntime.NileReference,
			HistoryDiscovery: emptyDiscovery{},
		}, config)
		if err != nil {
			t.Fatalf("compose Tron runtime: %v", err)
		}
		return bundle, bundle.Provision(context.Background())
	}

	defaults := historybackfill.DefaultConfig()
	floor := defaults.AttemptTimeout + defaults.ShutdownBudget
	for _, refused := range []time.Duration{
		// The shipped default, the exact boundary, and one nanosecond short of it.
		120 * time.Second, floor, floor - time.Nanosecond,
	} {
		t.Run("refuses "+refused.String(), func(t *testing.T) {
			bundle, err := compose(t, refused)
			if err == nil || !strings.Contains(err.Error(), "history task timeout must exceed") {
				t.Fatalf("provisioning with a %s task timeout = %v, want the ordering refusal",
					refused, err)
			}
			if bundle.HistoryTask() != nil {
				t.Fatal("the refused configuration still registered a history task")
			}
		})
	}

	t.Run("derives one when unset", func(t *testing.T) {
		bundle, err := compose(t, 0)
		if err != nil {
			t.Fatalf("provision Tron runtime: %v", err)
		}
		task := bundle.HistoryTask()
		if task == nil {
			t.Fatal("the provisioned runtime registered no history task")
		}
		if task.Timeout <= floor {
			t.Fatalf("derived history task timeout %s does not outlast an attempt plus its "+
				"%s shutdown budget", task.Timeout, defaults.ShutdownBudget)
		}
	})
}
