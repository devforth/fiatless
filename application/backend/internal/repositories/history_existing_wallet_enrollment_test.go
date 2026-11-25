package repositories_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

func activateExistingWalletWithoutHistory(t *testing.T, fixture historyActivationFixture) {
	t.Helper()
	store, err := walletallocation.NewSQLStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	job := fixture.claim(t, store, "legacy-active-"+uuid.NewString())
	if err := store.Complete(context.Background(), *job, fixture.allocation()); err != nil {
		t.Fatalf("activate pre-cutover wallet: %v", err)
	}
}

func addExistingWalletERC20Asset(t *testing.T, fixture historyActivationFixture) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coinID := uuid.New()
	if err := fixture.db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "existing-history-token-" + uuid.NewString(),
		Name: "Existing History Token", Symbol: "EHT", IsActive: true,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	assetID := uuid.New()
	decimals := 6
	contract := "0x" + strings.Repeat("77", 20)
	if err := fixture.db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: fixture.blockchainID,
		AssetKey: "evm:erc20:" + contract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + contract + `"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	verifiedPosition := int64(100)
	if err := fixture.db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: fixture.blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":"existing-wallet-cutover"}`)),
		CreatedAt:        now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: fixture.walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return assetID
}

func existingWalletEnqueuer(t *testing.T, blockchainID uuid.UUID) *historybackfill.ActivationEnqueuer {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		historybackfill.EVMActivationPlan(blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatal(err)
	}
	return enqueuer
}

func seedActiveHistoryStatusWallet(
	t *testing.T,
	fixture historyActivationFixture,
	status models.DepositHistorySyncStatus,
	createdAt time.Time,
) uuid.UUID {
	t.Helper()
	walletID := uuid.New()
	hex := strings.ReplaceAll(walletID.String(), "-", "")
	address := "0x" + hex + hex[:8]
	// One custody root per chain: a second wallet_meta would model a rotated seed, which the schema forbids.
	var root struct {
		MetaID uuid.UUID `gorm:"column:id"`
		Next   int       `gorm:"column:next_index"`
	}
	if err := fixture.db.Raw(`
		SELECT meta.id,
		       COALESCE((SELECT MAX(w."index") + 1 FROM wallets w WHERE w.meta_id = meta.id), 1)
		           AS next_index
		  FROM wallet_meta meta
		 WHERE meta.blockchain_id = ?
	`, fixture.blockchainID).Scan(&root).Error; err != nil || root.MetaID == uuid.Nil {
		t.Fatalf("the fixture chain has no custody root: id=%s err=%v", root.MetaID, err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: root.MetaID, Index: uint32(root.Next),
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", root.Next),
		CreatedAt:      createdAt, UpdatedAt: createdAt,
	}).Error; err != nil {
		t.Fatal(err)
	}
	actualAddressType := "evm_hex"
	completedAt := createdAt
	deposit := models.DepositWallet{
		ID: walletID, BlockchainID: fixture.blockchainID,
		WalletID: &walletID, ExternalID: "existing-status-" + walletID.String(),
		RequestedAddressType: "evm_hex", ActualAddressType: &actualAddressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: status,
		AttemptCount: 1, MaxAttempts: 5, CompletedAt: &completedAt,
		RequestedBy: "existing-wallet-cutover-test", CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	switch status {
	case models.DepositHistorySyncStatusCompleted:
		deposit.HistorySyncCompletedAt = &completedAt
	case models.DepositHistorySyncStatusFailed:
		code, message, retryable := "history_terminal", "History already failed.", false
		deposit.HistorySyncFailureCode = &code
		deposit.HistorySyncFailureMessage = &message
		deposit.HistorySyncFailureRetryable = &retryable
	}
	if err := fixture.db.Omit(clause.Associations).Create(&deposit).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: fixture.assetID, AllowlistRevision: 1, CreatedAt: createdAt,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return walletID
}

type existingBoundary struct {
	Position          int64     `json:"position"`
	BlockHash         string    `json:"block_hash"`
	CheckpointID      uuid.UUID `json:"checkpoint_id"`
	CheckpointVersion int64     `json:"checkpoint_version"`
	CheckpointStream  string    `json:"checkpoint_stream"`
}

func TestExistingWalletEnrollmentFreezesRequestedEVMStreamsAndIsIdempotent(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	tokenID := addExistingWalletERC20Asset(t, fixture)
	enqueuer := existingWalletEnqueuer(t, fixture.blockchainID)

	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{Processed: 1}) {
		t.Fatalf("first enrollment result = %#v", result)
	}

	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).Order("stream").Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Stream != "evm_tokentx" || jobs[1].Stream != "evm_txlist" {
		t.Fatalf("existing wallet EVM jobs = %#v", jobs)
	}
	wantAsset := map[string]uuid.UUID{"evm_txlist": fixture.assetID, "evm_tokentx": tokenID}
	for _, job := range jobs {
		if job.JobProtocol != models.HistoryBackfillJobProtocolCanonical ||
			job.DepositWalletID == nil || *job.DepositWalletID != fixture.walletID {
			t.Fatalf("existing wallet canonical job = %#v", job)
		}
		var boundary existingBoundary
		if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Position != 100 || boundary.BlockHash != "0xblock100" ||
			boundary.CheckpointID != fixture.checkpointID || boundary.CheckpointVersion != 0 ||
			boundary.CheckpointStream != "live:evm:canonical:v1" {
			t.Fatalf("existing wallet boundary = %#v", boundary)
		}
		var snapshots []models.HistoryBackfillJobAsset
		if err := fixture.db.Where("history_backfill_job_id = ?", job.ID).Find(&snapshots).Error; err != nil {
			t.Fatal(err)
		}
		if len(snapshots) != 1 || snapshots[0].ChainAssetID != wantAsset[job.Stream] ||
			snapshots[0].AllowlistRevision != 1 {
			t.Fatalf("%s asset snapshots = %#v", job.Stream, snapshots)
		}
	}

	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.Status != models.DepositWalletStatusActive ||
		deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("cutover enrollment changed deposit lifecycle = %#v", deposit)
	}
	var queuedEvents int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.queued'", fixture.walletID.String()).
		Count(&queuedEvents).Error; err != nil {
		t.Fatal(err)
	}
	if queuedEvents != 2 {
		t.Fatalf("existing wallet queued events = %d, want 2", queuedEvents)
	}

	second, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if second != (historybackfill.ExistingWalletEnrollmentResult{}) {
		t.Fatalf("idempotent enrollment result = %#v", second)
	}
	var jobCount int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).
		Where("deposit_wallet_id = ?", fixture.walletID).Count(&jobCount).Error; err != nil {
		t.Fatal(err)
	}
	if jobCount != 2 {
		t.Fatalf("idempotent enrollment created %d jobs, want 2", jobCount)
	}
}

func TestExistingWalletEnrollmentIsBoundedAndDeterministic(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	var first models.DepositWallet
	if err := fixture.db.First(&first, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	secondID := seedActiveHistoryStatusWallet(
		t, fixture, models.DepositHistorySyncStatusPending, first.CreatedAt.Add(time.Second),
	)
	enqueuer := existingWalletEnqueuer(t, fixture.blockchainID)

	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{Processed: 1, Remaining: 1}) {
		t.Fatalf("bounded enrollment result = %#v", result)
	}
	var firstJobs, secondJobs int64
	fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", fixture.walletID).Count(&firstJobs)
	fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", secondID).Count(&secondJobs)
	if firstJobs != 1 || secondJobs != 0 {
		t.Fatalf("deterministic first/second jobs = %d/%d, want 1/0", firstJobs, secondJobs)
	}

	result, err = enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{Processed: 1}) {
		t.Fatalf("bounded drain result = %#v", result)
	}

	// No history floor: the address predates this deployment, so a floor would invent evidence of an empty past.
	var floor *int64
	if err := fixture.db.Raw(`
		SELECT history_floor_position FROM deposit_wallets WHERE id = ?
	`, fixture.walletID).Scan(&floor).Error; err != nil {
		t.Fatalf("read the enrolled wallet's history floor: %v", err)
	}
	if floor != nil {
		t.Fatalf("enrollment recorded a history floor of %d for a wallet whose "+
			"address predates this deployment; nothing establishes that the chain "+
			"below it is empty", *floor)
	}
}

func TestExistingWalletEnrollmentConcurrentReplicasCreateOneGeneration(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	addExistingWalletERC20Asset(t, fixture)
	enqueuer := existingWalletEnqueuer(t, fixture.blockchainID)

	start := make(chan struct{})
	type response struct {
		result historybackfill.ExistingWalletEnrollmentResult
		err    error
	}
	responses := make(chan response, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result, err := enqueuer.EnqueueExistingWallets(
				context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
			)
			responses <- response{result: result, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(responses)
	processed := 0
	for response := range responses {
		if response.err != nil {
			t.Fatalf("concurrent enrollment: %v", response.err)
		}
		processed += response.result.Processed
	}
	if processed != 1 {
		t.Fatalf("concurrent processed wallets = %d, want 1", processed)
	}
	var jobs, events int64
	fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", fixture.walletID).Count(&jobs)
	fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.queued'", fixture.walletID.String()).Count(&events)
	if jobs != 2 || events != 2 {
		t.Fatalf("concurrent jobs/events = %d/%d, want 2/2", jobs, events)
	}
}

func TestExistingWalletEnrollmentSkipsAnyPreexistingCanonicalJob(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	nativeOnly, err := historybackfill.NewActivationEnqueuer(historybackfill.ActivationPlan{
		BlockchainID: fixture.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4,
		Streams: []historybackfill.StreamPlan{{
			Provider: "etherscan_v2", Stream: "evm_txlist",
			AssetStandards: []models.AssetStandard{models.AssetStandardNative},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := nativeOnly.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	); err != nil || result.Processed != 1 {
		t.Fatalf("seed preexisting canonical job: result=%#v err=%v", result, err)
	}
	addExistingWalletERC20Asset(t, fixture)

	result, err := existingWalletEnqueuer(t, fixture.blockchainID).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 10,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{}) {
		t.Fatalf("preexisting-job enrollment result = %#v", result)
	}
	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Stream != "evm_txlist" {
		t.Fatalf("preexisting canonical job was supplemented/reset = %#v", jobs)
	}
}

func TestExistingWalletEnrollmentSkipsInactiveAndTerminalHistory(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	runningID := seedActiveHistoryStatusWallet(t, fixture, models.DepositHistorySyncStatusRunning, now.Add(-3*time.Second))
	completedID := seedActiveHistoryStatusWallet(t, fixture, models.DepositHistorySyncStatusCompleted, now.Add(-2*time.Second))
	failedID := seedActiveHistoryStatusWallet(t, fixture, models.DepositHistorySyncStatusFailed, now.Add(-time.Second))

	result, err := existingWalletEnqueuer(t, fixture.blockchainID).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 10,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{}) {
		t.Fatalf("inactive/terminal result = %#v", result)
	}
	for id, want := range map[uuid.UUID]models.DepositHistorySyncStatus{
		fixture.walletID: models.DepositHistorySyncStatusPending,
		runningID:        models.DepositHistorySyncStatusRunning,
		completedID:      models.DepositHistorySyncStatusCompleted,
		failedID:         models.DepositHistorySyncStatusFailed,
	} {
		var deposit models.DepositWallet
		if err := fixture.db.First(&deposit, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if deposit.HistorySyncStatus != want {
			t.Fatalf("wallet %s history status = %s, want %s", id, deposit.HistorySyncStatus, want)
		}
	}
	var jobs int64
	fixture.db.Model(&models.HistoryBackfillJob{}).Count(&jobs)
	if jobs != 0 {
		t.Fatalf("inactive/terminal enrollment created %d jobs", jobs)
	}
}

func TestExistingWalletEnrollmentCheckpointRaceFreezesExactHAndLeavesHPlusOne(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	enqueuer := existingWalletEnqueuer(t, fixture.blockchainID)

	scannerTx := fixture.db.Begin()
	if scannerTx.Error != nil {
		t.Fatal(scannerTx.Error)
	}
	defer scannerTx.Rollback()
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := scannerTx.Raw("SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE", fixture.checkpointID).
		Scan(&locked).Error; err != nil || locked.ID != fixture.checkpointID {
		t.Fatalf("lock scanner checkpoint: id=%s err=%v", locked.ID, err)
	}

	type response struct {
		result historybackfill.ExistingWalletEnrollmentResult
		err    error
	}
	completed := make(chan response, 1)
	go func() {
		result, err := enqueuer.EnqueueExistingWallets(
			context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
		)
		completed <- response{result: result, err: err}
	}()
	select {
	case response := <-completed:
		t.Fatalf("cutover bypassed checkpoint lock: result=%#v err=%v", response.result, response.err)
	case <-time.After(100 * time.Millisecond):
	}
	var jobsBeforeCommit int64
	if err := scannerTx.Model(&models.HistoryBackfillJob{}).
		Where("deposit_wallet_id = ?", fixture.walletID).Count(&jobsBeforeCommit).Error; err != nil {
		t.Fatal(err)
	}
	if jobsBeforeCommit != 0 {
		t.Fatalf("history job visible before H handoff commit: %d", jobsBeforeCommit)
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
	completionResult := <-completed
	if completionResult.err != nil || completionResult.result.Processed != 1 || completionResult.result.Remaining != 0 {
		t.Fatalf("cutover after H commit: result=%#v err=%v", completionResult.result, completionResult.err)
	}

	var job models.HistoryBackfillJob
	if err := fixture.db.First(&job, "deposit_wallet_id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	var boundary existingBoundary
	if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil {
		t.Fatal(err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	if boundary.Position != 101 || boundary.BlockHash != "0xblock101" || checkpoint.NextPosition != 102 {
		t.Fatalf("cutover H/H+1 = boundary %#v checkpoint next %d", boundary, checkpoint.NextPosition)
	}
}

func TestExistingWalletEnrollmentRollsBackBadCheckpoint(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	activateExistingWalletWithoutHistory(t, fixture)
	if err := fixture.db.Exec(
		"UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE id = ?", fixture.checkpointID,
	).Error; err != nil {
		t.Fatal(err)
	}

	// A stale scanner clears by itself: the pass fails nothing and spends no attempt, but names the reason.
	result, err := existingWalletEnqueuer(t, fixture.blockchainID).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	)
	if err != nil {
		t.Fatalf("bad-checkpoint error = %v, want a pass that waits without failing", err)
	}
	if result != (historybackfill.ExistingWalletEnrollmentResult{Remaining: 1}) {
		t.Fatalf("bad-checkpoint result = %#v", result)
	}
	var enrollment struct {
		Attempts int
		Error    *string
	}
	if err := fixture.db.Raw(`SELECT history_enrollment_attempts AS attempts, history_enrollment_error AS error
		FROM deposit_wallets WHERE id = ?`, fixture.walletID).Scan(&enrollment).Error; err != nil {
		t.Fatal(err)
	}
	if enrollment.Attempts != 0 || enrollment.Error == nil ||
		!strings.Contains(*enrollment.Error, "history_checkpoint_unavailable") {
		t.Fatalf("bad-checkpoint enrollment = %+v, want no attempt spent and the reason named", enrollment)
	}
	var jobs, assets, events int64
	fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", fixture.walletID).Count(&jobs)
	fixture.db.Model(&models.HistoryBackfillJobAsset{}).Where("deposit_wallet_id = ?", fixture.walletID).Count(&assets)
	fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.queued'", fixture.walletID.String()).Count(&events)
	if jobs != 0 || assets != 0 || events != 0 {
		t.Fatalf("bad-checkpoint rollback jobs/assets/events = %d/%d/%d", jobs, assets, events)
	}
	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.Status != models.DepositWalletStatusActive ||
		deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("bad-checkpoint rollback changed deposit = %#v", deposit)
	}
}

func TestExistingWalletEnrollmentRequiresPositiveLimit(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	enqueuer := existingWalletEnqueuer(t, fixture.blockchainID)
	for _, limit := range []int{0, -1} {
		if _, err := enqueuer.EnqueueExistingWallets(
			context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, limit,
		); err == nil {
			t.Fatalf("accepted enrollment limit %d", limit)
		}
	}
}
