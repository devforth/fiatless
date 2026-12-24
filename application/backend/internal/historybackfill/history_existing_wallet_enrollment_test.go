package historybackfill_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

// An address from before this deployment, enrolled as an existing wallet: it holds no creation floor.
func forgetCreationFloor(t *testing.T, fixture historyActivationFixture) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `UPDATE deposit_wallets SET history_floor_position = NULL WHERE id = ?`,
		fixture.walletID)
}

func addExistingWalletERC20Asset(t *testing.T, fixture historyActivationFixture) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coinID := uuid.New()
	if err := fixture.db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "existing-history-token-" + uuid.NewString(),
		Name: "Existing History Token", Symbol: "EHT",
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
		RegisteredRevision: 1, CreatedAt: now,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":"existing-wallet-cutover"}`)), UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return assetID
}

func existingWalletEnqueuer(t *testing.T, blockchainID uuid.UUID) *historybackfill.EnrollmentEnqueuer {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(blockchainID, time.Minute, 4),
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
		       COALESCE((SELECT MAX(w.derivation_index) + 1 FROM wallets w WHERE w.meta_id = meta.id), 1)
		           AS next_index
		  FROM wallet_meta meta
		 WHERE meta.blockchain_id = ?
	`, fixture.blockchainID).Scan(&root).Error; err != nil || root.MetaID == uuid.Nil {
		t.Fatalf("the fixture chain has no custody root: id=%s err=%v", root.MetaID, err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: root.MetaID, DerivationIndex: uint32(root.Next),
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
		ActualAddressType: &actualAddressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: status,
		RequestedBy: "existing-wallet-cutover-test", CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	switch status {
	case models.DepositHistorySyncStatusCompleted:
		deposit.HistorySyncCompletedAt = &completedAt
	case models.DepositHistorySyncStatusFailed:
		code, message := "history_terminal", "History already failed."
		deposit.HistorySyncFailureCode = &code
		deposit.HistorySyncFailureMessage = &message
	}
	if err := fixture.db.Omit(clause.Associations).Create(&deposit).Error; err != nil {
		t.Fatal(err)
	}
	return walletID
}

func TestExistingWalletEnrollmentIsBoundedAndDeterministic(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	forgetCreationFloor(t, fixture)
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
	forgetCreationFloor(t, fixture)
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
		wg.Go(func() {
			<-start
			result, err := enqueuer.EnqueueExistingWallets(
				context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
			)
			responses <- response{result: result, err: err}
		})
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
	var jobs int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", fixture.walletID).
		Count(&jobs).Error; err != nil || jobs != 1 {
		t.Fatalf("concurrent jobs = %d (%v), want 1", jobs, err)
	}
}

func TestExistingWalletEnrollmentSkipsAnyPreexistingCanonicalJob(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	forgetCreationFloor(t, fixture)
	nativeOnly, err := historybackfill.NewEnrollmentEnqueuer(historybackfill.EnrollmentPlan{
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

func TestExistingWalletEnrollmentSkipsRunningAndTerminalHistory(t *testing.T) {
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
	// The fixture's wallet alone is pending.
	if result != (historybackfill.ExistingWalletEnrollmentResult{Processed: 1}) {
		t.Fatalf("running/terminal result = %#v", result)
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
	fixture.db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id <> ?", fixture.walletID).Count(&jobs)
	if jobs != 0 {
		t.Fatalf("running/terminal enrollment created %d jobs", jobs)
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
