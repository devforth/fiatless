package historybackfill_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

type historyActivationFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	walletID     uuid.UUID
	address      string
	checkpointID uuid.UUID
}

func newHistoryActivationFixture(t *testing.T) historyActivationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	decimals := 18
	asset := testutil.SeedExternalAssetFixture(t, db, "ethereum", &decimals, ledger.AmountModelAtomicInteger)
	walletID := uuid.New()
	metaID := uuid.New()
	address := "0x" + strings.Repeat("44", 20)
	testutil.SeedCustodyRoot(t, db, metaID, asset.NetworkID, "0x"+strings.Repeat("33", 20))
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, DerivationIndex: 1,
		DerivationPath: "m/44'/60'/0'/0/1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	addressType := "evm_hex"
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: asset.NetworkID, WalletID: &walletID,
		ExternalID:        "history-activation-" + walletID.String(),
		ActualAddressType: &addressType, Address: &address,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "history-activation-test",
		CreatedAt:         now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	hash := "0xblock100"
	position := int64(100)
	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: checkpointID, BlockchainID: asset.NetworkID,
		Stream: "live:evm:canonical:v1", NextPosition: 101,
		LastBlockHash: &hash, AllowlistRevision: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: new(int64(0)),
	}).Error; err != nil {
		t.Fatal(err)
	}
	testutil.SetCreationFloor(t, db, walletID)
	return historyActivationFixture{
		db: db, blockchainID: asset.NetworkID,
		assetID: asset.AssetID, walletID: walletID, address: address, checkpointID: checkpointID,
	}
}

// The history lane's enrollment pass, which alone queues a wallet's history now.
func (f historyActivationFixture) enroll(ctx context.Context) (historybackfill.ExistingWalletEnrollmentResult, error) {
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(f.blockchainID, time.Minute, 4),
	)
	if err != nil {
		return historybackfill.ExistingWalletEnrollmentResult{}, err
	}
	return enqueuer.EnqueueExistingWallets(ctx, f.db, []uuid.UUID{f.blockchainID}, 5)
}

// Another active wallet beside the fixture's, at index, with its creation floor.
func (f historyActivationFixture) addWallet(t *testing.T, index uint32) uuid.UUID {
	t.Helper()
	walletID := uuid.New()
	address := fmt.Sprintf("0x%040x", 0x4400+index)
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, id, ?, ? FROM wallet_meta WHERE blockchain_id = ?`,
		walletID, address, index, fmt.Sprintf("m/44'/60'/0'/0/%d", index), f.blockchainID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		       actual_address_type, address, status, history_sync_status, requested_by)
		VALUES (?, ?, ?, ?, 'evm_hex', ?, 'active', 'pending',
		        'history-test')`,
		walletID, f.blockchainID, walletID, "history-wallet-"+walletID.String(), address)
	testutil.SetCreationFloor(t, f.db, walletID)
	return walletID
}

// A burst of new wallets takes the checkpoint lock once a pass, not once a wallet, and all of them share the
// boundary frozen under it.
func TestOneEnrollmentPassFreezesOneBoundaryForAHundredWallets(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	for index := uint32(2); index <= 100; index++ {
		fixture.addWallet(t, index)
	}
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(fixture.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatal(err)
	}
	captured, statements := testutil.CaptureSQL(fixture.db)
	result, err := enqueuer.EnqueueExistingWallets(context.Background(), captured, []uuid.UUID{fixture.blockchainID}, 100)
	if err != nil || result.Processed != 100 || result.Remaining != 0 {
		t.Fatalf("one pass over a hundred wallets = %+v, %v; want all hundred enrolled", result, err)
	}
	locks := 0
	for _, statement := range *statements {
		if strings.Contains(statement, "chain_sync_checkpoints") && strings.Contains(statement, "FOR UPDATE") {
			locks++
		}
	}
	if locks != 1 {
		t.Fatalf("the pass locked the live checkpoint %d time(s) for a hundred wallets, want once", locks)
	}
	var boundaries []string
	if err := fixture.db.Raw(`
		SELECT DISTINCT frozen_upper_boundary->>'position' FROM history_backfill_jobs WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&boundaries).Error; err != nil {
		t.Fatal(err)
	}
	if len(boundaries) != 1 || boundaries[0] != "100" {
		t.Fatalf("the hundred wallets were frozen at %v, want the one boundary 100", boundaries)
	}
}

// Calls seen with every statement a session runs, once it has run.
type statementHook struct {
	gormlogger.Interface
	seen func(string)
}

func (h statementHook) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return statementHook{Interface: h.Interface.LogMode(level), seen: h.seen}
}

func (h statementHook) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	statement, _ := fc()
	h.seen(statement)
	h.Interface.Trace(ctx, begin, fc, err)
}

// A hundred wallets created through POST /wallets' own store in one burst, then one pass of the history lane: it
// enrolls all hundred, and a block write that arrives while it holds the checkpoint waits no longer than its budget.
func TestAHundredNewWalletsEnrollInOnePassWithinItsBudget(t *testing.T) {
	testutil.Budget(t)
	const createBudget, passBudget = 10 * time.Second, 2 * time.Second
	fixture := newHistoryActivationFixture(t)
	if result, err := fixture.enroll(context.Background()); err != nil || result.Processed != 1 {
		t.Fatalf("enroll the fixture's wallet first: %+v, %v", result, err)
	}
	// The fixture's wallet holds index 1.
	testutil.MustExec(t, fixture.db, `UPDATE wallet_meta SET last_index = 1 WHERE blockchain_id = ?`, fixture.blockchainID)
	store := repositoriestest.NewExternalStore(t, fixture.db, fixture.blockchainID)
	started := time.Now()
	for customer := range 100 {
		label := fmt.Sprintf("burst-%d-%s", customer, uuid.NewString())
		if created, err := store.CreateDepositWallet(context.Background(), repositoriestest.CreationParams(fixture.blockchainID, label)); err != nil || created.StatusCode != 201 {
			t.Fatalf("create wallet %d = %+v, %v", customer, created, err)
		}
	}
	if took := time.Since(started); took > createBudget {
		t.Fatalf("a hundred POST /wallets took %s, over the budget %s", took, createBudget)
	}

	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(fixture.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatal(err)
	}
	locked, pass := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	passDB := fixture.db.Session(&gorm.Session{Logger: statementHook{Interface: fixture.db.Logger, seen: func(statement string) {
		if strings.Contains(statement, "chain_sync_checkpoints") && strings.Contains(statement, "FOR UPDATE") {
			once.Do(func() { close(locked) })
		}
	}}})
	var result historybackfill.ExistingWalletEnrollmentResult
	started = time.Now()
	go func() {
		var err error
		result, err = enqueuer.EnqueueExistingWallets(context.Background(), passDB, []uuid.UUID{fixture.blockchainID}, 100)
		pass <- err
	}()
	select {
	case <-locked:
	case err := <-pass:
		t.Fatalf("the pass ended (%v) without locking the live checkpoint", err)
	case <-time.After(passBudget):
		t.Fatalf("the pass took no checkpoint lock within %s", passBudget)
	}
	// A block write arrives while the pass holds the checkpoint, as the scanner's does, and times its wait.
	blockWrite := fixture.db.Begin()
	if blockWrite.Error != nil {
		t.Fatal(blockWrite.Error)
	}
	defer blockWrite.Rollback()
	waited := time.Now()
	testutil.MustExec(t, blockWrite, `SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR NO KEY UPDATE`, fixture.checkpointID)
	wait := time.Since(waited)
	if err := blockWrite.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-pass; err != nil || result.Processed != 100 || result.Remaining != 0 {
		t.Fatalf("one pass over a hundred new wallets = %+v, %v; want all hundred enrolled", result, err)
	}
	took := time.Since(started)
	t.Logf("a hundred POST /wallets, then one pass in %s; the block write waited %s", took, wait)
	if took > passBudget || wait > passBudget {
		t.Fatalf("the pass took %s and held a block write %s, over the budget %s", took, wait, passBudget)
	}
}

func TestTheEnrollmentPassFreezesTheHistoryBoundaryAndEnqueuesTheStreams(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	tokenID := addExistingWalletERC20Asset(t, fixture)
	if result, err := fixture.enroll(context.Background()); err != nil || result.Processed != 1 {
		t.Fatalf("enroll the wallet: %+v, %v", result, err)
	}

	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending || deposit.HistoryFloorPosition == nil ||
		*deposit.HistoryFloorPosition != 100 {
		t.Fatalf("enrolled deposit = %#v, want pending with the creation floor 100", deposit)
	}
	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).
		Order("stream").Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Stream != "evm_history" {
		t.Fatalf("native EVM history jobs = %#v", jobs)
	}
	for _, historyJob := range jobs {
		if historyJob.DepositWalletID == nil || *historyJob.DepositWalletID != fixture.walletID {
			t.Fatalf("history job identity = %#v", historyJob)
		}
		var boundary struct {
			Position          int64     `json:"position"`
			BlockHash         string    `json:"block_hash"`
			CheckpointID      uuid.UUID `json:"checkpoint_id"`
			CheckpointVersion int64     `json:"checkpoint_version"`
		}
		if err := json.Unmarshal(historyJob.FrozenUpperBoundary, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Position != 100 || boundary.BlockHash != "0xblock100" ||
			boundary.CheckpointID != fixture.checkpointID || boundary.CheckpointVersion != 0 {
			t.Fatalf("frozen boundary = %#v", boundary)
		}
	}
	var snapshot []uuid.UUID
	if err := fixture.db.Model(&models.HistoryBackfillJobAsset{}).
		Where("history_backfill_job_id = ?", jobs[0].ID).Pluck("chain_asset_id", &snapshot).Error; err != nil {
		t.Fatal(err)
	}
	if len(snapshot) != 2 || !slices.Contains(snapshot, fixture.assetID) || !slices.Contains(snapshot, tokenID) {
		t.Fatalf("history asset snapshot = %v, want the native asset and the token", snapshot)
	}

	if result, err := fixture.enroll(context.Background()); err != nil || result != (historybackfill.ExistingWalletEnrollmentResult{}) {
		t.Fatalf("a second pass over the enrolled wallet = %+v, %v; want nothing left to do", result, err)
	}
	var enrolled int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Count(&enrolled).Error; err != nil || enrolled != 1 {
		t.Fatalf("history jobs after a second pass = %d (%v), want the first one alone", enrolled, err)
	}
}

// The database keeps both: a walk covers the range it was given, and a finished one is never reopened.
func TestAHistoryJobKeepsItsBoundaryAndItsEnd(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	if result, err := fixture.enroll(context.Background()); err != nil || result.Processed != 1 {
		t.Fatalf("enroll the wallet: %+v, %v", result, err)
	}
	set := func(assignment string) error {
		return fixture.db.Exec(`UPDATE history_backfill_jobs SET `+assignment+` WHERE deposit_wallet_id = ?`, fixture.walletID).Error
	}
	testutil.RequireRefusal(t, set(`frozen_upper_boundary = jsonb_set(frozen_upper_boundary, '{position}', '999')`),
		"55000", "upper boundary is frozen", "move a job's boundary")
	if err := set(`status = 'completed', completed_at = now()`); err != nil {
		t.Fatalf("complete the job: %v", err)
	}
	testutil.RequireRefusal(t, set(`opaque_cursor = '{"page":2}'`), "55000", "terminal history backfill jobs are immutable",
		"move a finished job's cursor")
}

// No checkpoint is a scanner not yet running: the network sits out the pass, spending nothing, and enqueues nothing.
func TestTheEnrollmentPassWaitsOutAMissingLiveCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	if err := fixture.db.Delete(&models.ChainSyncCheckpoint{}, "id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	if result, err := fixture.enroll(context.Background()); err != nil || result.Processed != 0 || result.Remaining != 1 {
		t.Fatalf("enrollment without a checkpoint = %+v, %v; want the wallet still waiting and no error", result, err)
	}
	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	var jobs int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Count(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("enrollment without a checkpoint left %d job(s) and history %q, want none and pending",
			jobs, deposit.HistorySyncStatus)
	}
}

// A block write holds the checkpoint: the pass waits for it, then freezes the block it wrote, so H and H+1 hand off.
func TestTheEnrollmentPassWaitsForABlockWriteAndFreezesItsBlock(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)

	scannerTx := fixture.db.Begin()
	if scannerTx.Error != nil {
		t.Fatal(scannerTx.Error)
	}
	defer scannerTx.Rollback()
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := scannerTx.Raw(`
		SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE
	`, fixture.checkpointID).Scan(&locked).Error; err != nil || locked.ID != fixture.checkpointID {
		t.Fatalf("lock scanner checkpoint: id=%s err=%v", locked.ID, err)
	}

	completion := make(chan error, 1)
	go func() {
		_, err := fixture.enroll(context.Background())
		completion <- err
	}()
	select {
	case err := <-completion:
		t.Fatalf("enrollment bypassed the checkpoint lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := scannerTx.Exec(`
		UPDATE chain_sync_checkpoints
		SET next_position = 102, last_block_hash = '0xblock101', version = version + 1,
			observed_position = 101, observed_hash = '0xblock101',
			node_heads_observed_at = clock_timestamp(),
			last_successful_scan_at = clock_timestamp(), scanner_stale = false,
			scanner_lag = 0, updated_at = clock_timestamp()
		WHERE id = ?
	`, fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	if err := scannerTx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-completion; err != nil {
		t.Fatalf("enroll after the scanner's commit: %v", err)
	}

	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("history jobs = %d, want 1", len(jobs))
	}
	for _, historyJob := range jobs {
		var boundary struct {
			Position int64 `json:"position"`
		}
		if err := json.Unmarshal(historyJob.FrozenUpperBoundary, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Position != 101 {
			t.Fatalf("history boundary = %d, want scanner-committed H=101", boundary.Position)
		}
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.NextPosition != 102 {
		t.Fatalf("live handoff checkpoint = %d, want 102", checkpoint.NextPosition)
	}
}
