package historybackfill_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type enrollmentFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	coinID       uuid.UUID
	assetID      uuid.UUID
	metaID       uuid.UUID
	index        uint32
}

// newEnrollmentFixture must stay healthy, so a wallet that fails does so for its own reason.
func newEnrollmentFixture(t *testing.T) *enrollmentFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	mustCreate(t, db, &models.Coin{
		ID: coinID, Code: "enroll-" + uuid.NewString(), Name: "Enrollment asset",
		Symbol: "ENR",
	})
	mustCreate(t, db, &models.Chain{
		ID: chainID, Code: "ethereum", Name: "ethereum", Symbol: "ENR",
		NativeCoinID: &coinID, IsActive: true,
	})
	mustCreate(t, db, &models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "ethereum enrollment", Symbol: "ENR",
		Network: models.BlockchainNetwork(models.EthereumTestnetSepolia),
	})
	for _, revision := range []int64{1, 2} {
		mustCreate(t, db, &models.AssetAllowlistRevision{
			BlockchainID: blockchainID, Revision: revision,
			Manifest:    datatypes.JSON([]byte(`[]`)),
			ContentHash: fmt.Sprintf("sha256:enroll-%s-%d", blockchainID, revision),
			CreatedBy:   "enrollment-test", ActivatedAt: now,
		})
	}
	decimals := 18
	assetID := uuid.New()
	mustCreate(t, db, &models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
		State:              models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	})

	hash := "0x" + strings.Repeat("ab", 32)
	position := int64(100)
	lag := int64(0)
	mustCreate(t, db, &models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: "live:evm:canonical:v1",
		NextPosition: 101, LastBlockHash: &hash, AllowlistRevision: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	})

	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, "0x"+strings.Repeat("33", 20))
	return &enrollmentFixture{
		db: db, blockchainID: blockchainID, coinID: coinID,
		assetID: assetID, metaID: metaID,
	}
}

// requests <= 0 seeds a wallet with no requested asset.
func (f *enrollmentFixture) seedWallet(t *testing.T, label string, createdAt time.Time, requests int64) uuid.UUID {
	t.Helper()
	f.index++
	walletID := uuid.New()
	address := fmt.Sprintf("0x%040x", f.index)
	mustCreate(t, f.db, &models.Wallet{
		ID: walletID, Address: address, MetaID: f.metaID, DerivationIndex: f.index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.index),
	})
	addressCopy, typeCopy := address, "evm_hex"
	mustCreate(t, f.db, &models.DepositWallet{
		ID: walletID, BlockchainID: f.blockchainID,
		WalletID: &walletID, ExternalID: label + "-" + walletID.String(),
		ActualAddressType: &typeCopy, Address: &addressCopy,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "enrollment-test",
		CreatedAt:         createdAt, UpdatedAt: createdAt,
	})
	if requests > 0 {
		mustCreate(t, f.db, &models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: f.blockchainID,
			ChainAssetID: f.assetID, CreatedAt: createdAt,
		})
	}
	return walletID
}

// A native and a token stream, so a wallet that requests a token has two jobs that finish apart.
func (f *enrollmentFixture) enqueuer(t *testing.T) *historybackfill.EnrollmentEnqueuer {
	t.Helper()
	native, token := evmStreamKeys(f.blockchainID)
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(historybackfill.EnrollmentPlan{
		BlockchainID: f.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4,
		Streams: []historybackfill.StreamPlan{
			{Provider: native.Provider, Stream: native.Stream,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
			{Provider: token.Provider, Stream: token.Stream,
				AssetStandards: []models.AssetStandard{models.AssetStandardEVMERC20}},
		},
	})
	if err != nil {
		t.Fatalf("construct history activation enqueuer: %v", err)
	}
	return enqueuer
}

type enrollmentState struct {
	SyncStatus     string  `gorm:"column:history_sync_status"`
	FailureCode    *string `gorm:"column:history_sync_failure_code"`
	FailureMessage *string `gorm:"column:history_sync_failure_message"`
	Attempts       int     `gorm:"column:history_enrollment_attempts"`
	Jobs           int64
}

func (f *enrollmentFixture) state(t *testing.T, walletID uuid.UUID) enrollmentState {
	t.Helper()
	var state enrollmentState
	if err := f.db.Raw(`
		SELECT history_sync_status, history_sync_failure_code, history_sync_failure_message,
		       history_enrollment_attempts
		FROM deposit_wallets WHERE id = ?
	`, walletID).Scan(&state).Error; err != nil {
		t.Fatalf("read enrollment state: %v", err)
	}
	if err := f.db.Raw(
		`SELECT COUNT(*) FROM history_backfill_jobs WHERE deposit_wallet_id = ?`, walletID,
	).Scan(&state.Jobs).Error; err != nil {
		t.Fatalf("count history jobs: %v", err)
	}
	return state
}

func mustCreate(t *testing.T, db *gorm.DB, record any) {
	t.Helper()
	if err := db.Omit(clause.Associations).Create(record).Error; err != nil {
		t.Fatalf("seed %T: %v", record, err)
	}
}

// An operator changing the asset's state holds its row: a new customer's history is planned beside it.
func TestANewWalletsHistoryIsPlannedWhileADoorHoldsItsAsset(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	walletID := fixture.seedWallet(t, "beside-a-door", time.Now().UTC().Add(-time.Hour), 1)
	door := fixture.db.Begin()
	defer door.Rollback()
	testutil.MustExec(t, door, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`, fixture.assetID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(ctx, fixture.db, []uuid.UUID{fixture.blockchainID},
		5); err != nil || fixture.state(t, walletID).Jobs == 0 {
		t.Fatalf("the wallet's history beside the door: %v, %d jobs", err, fixture.state(t, walletID).Jobs)
	}
}

// The poisoned wallet is the oldest, so the scan selects it first (head of line).
func TestOnePoisonedWalletCannotStarveTheEnrollmentQueue(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	base := time.Now().UTC().Add(-time.Hour)
	// No requested assets: deterministic, and no retry can change it.
	poisoned := fixture.seedWallet(t, "poisoned", base, 0)
	healthy := []uuid.UUID{
		fixture.seedWallet(t, "healthy-a", base.Add(time.Second), 1),
		fixture.seedWallet(t, "healthy-b", base.Add(2*time.Second), 1),
	}

	result, err := fixture.enqueuer(t).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	)
	if err == nil || !strings.Contains(err.Error(), "history_assets_unavailable") {
		t.Fatalf("pass error = %v, want the poisoned wallet's reason", err)
	}
	if result.Processed != len(healthy) {
		t.Fatalf("processed %d wallets, want %d: the poisoned wallet starved the queue",
			result.Processed, len(healthy))
	}
	for index, walletID := range healthy {
		if state := fixture.state(t, walletID); state.Jobs == 0 {
			t.Fatalf("healthy wallet %d was never enrolled: %#v", index, state)
		}
	}

	state := fixture.state(t, poisoned)
	if state.Jobs != 0 {
		t.Fatalf("poisoned wallet created %d jobs", state.Jobs)
	}
	if state.SyncStatus != "failed" {
		t.Fatalf("poisoned wallet status = %q, want a truthful terminal state", state.SyncStatus)
	}
	if state.FailureCode == nil || *state.FailureCode != "history_assets_unavailable" {
		t.Fatalf("poisoned wallet failure code = %v", state.FailureCode)
	}
	if state.FailureMessage == nil || strings.TrimSpace(*state.FailureMessage) == "" {
		t.Fatalf("poisoned wallet has no public failure message")
	}
	// Reset by the failed transition, or a history-resume (which only re-pends the row) would be a no-op.
	if state.Attempts != 0 {
		t.Fatalf("poisoned wallet kept %d attempts after failing", state.Attempts)
	}

	next, err := fixture.enqueuer(t).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	)
	if err != nil || next.Processed != 0 || next.Remaining != 0 {
		t.Fatalf("second pass = %#v, %v", next, err)
	}
}

// A stale scanner clears by itself: each pass names why the wallet waits in the log, spends nothing and fails no pass,
// however long it lasts, and the wallet is enrolled once the scanner is healthy, with no resume.
func TestAScannerThatIsBehindNeverSpendsAnEnrollmentAttempt(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	logs := captureLogs(t)
	waiting := fixture.seedWallet(t, "waiting", time.Now().UTC().Add(-time.Hour), 1)
	if err := fixture.db.Exec(
		`UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
		fixture.blockchainID,
	).Error; err != nil {
		t.Fatal(err)
	}

	enqueuer := fixture.enqueuer(t)
	for pass := 1; pass <= 2*historybackfill.DefaultEnrollmentMaxAttempts; pass++ {
		if _, err := enqueuer.EnqueueExistingWallets(
			context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
		); err != nil {
			t.Fatalf("pass %d failed the task cycle on a scanner that is behind: %v", pass, err)
		}
		state := fixture.state(t, waiting)
		if state.SyncStatus != "pending" || state.Attempts != 0 || state.Jobs != 0 {
			t.Fatalf("after pass %d the waiting wallet is %#v, want pending, no attempt spent, no job", pass, state)
		}
		if got := waits(logs, fixture.blockchainID); got != pass {
			t.Fatalf("after pass %d the log names the wait %d times, want once a pass:\n%s", pass, got, logs)
		}
	}

	if err := fixture.db.Exec(
		`UPDATE chain_sync_checkpoints SET scanner_stale = FALSE WHERE blockchain_id = ?`,
		fixture.blockchainID,
	).Error; err != nil {
		t.Fatal(err)
	}
	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	)
	if err != nil || result.Processed != 1 {
		t.Fatalf("enrollment once the scanner is healthy = %#v, %v", result, err)
	}
	if state := fixture.state(t, waiting); state.Jobs == 0 || waits(logs, fixture.blockchainID) != 2*historybackfill.DefaultEnrollmentMaxAttempts {
		t.Fatalf("the waiting wallet was not enrolled cleanly: %#v, %d waits logged", state, waits(logs, fixture.blockchainID))
	}
}

// A stale network sits out the pass at once, named once in the log: it neither starves the other network nor is asked
// again for each of its wallets.
func TestAStaleNetworkSitsOutThePassWithoutStarvingTheOther(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	logs := captureLogs(t)
	second := fixture.secondNetwork(t)
	base := time.Now().UTC().Add(-time.Hour)
	stale := []uuid.UUID{
		fixture.seedWallet(t, "stale-a", base, 1),
		fixture.seedWallet(t, "stale-b", base.Add(time.Second), 1),
	}
	healthy := fixture.seedWalletOn(t, second, "healthy", base.Add(2*time.Second), 1)
	if err := fixture.db.Exec(
		`UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`, fixture.blockchainID,
	).Error; err != nil {
		t.Fatal(err)
	}
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(fixture.blockchainID, time.Minute, 4),
		historybackfill.EVMEnrollmentPlan(second.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID, second.blockchainID}, 5)
	if err != nil || result.Processed != 1 || result.Remaining != 2 {
		t.Fatalf("pass = %#v, %v; want the healthy network's wallet enrolled and both stale ones still waiting", result, err)
	}
	if state := fixture.state(t, healthy); state.Jobs == 0 {
		t.Fatalf("the healthy network's wallet was not enrolled: %#v", state)
	}
	for _, walletID := range stale {
		if state := fixture.state(t, walletID); state.Jobs != 0 || state.Attempts != 0 || state.SyncStatus != "pending" {
			t.Fatalf("a stale network's wallet moved: %#v", state)
		}
	}
	if waits(logs, fixture.blockchainID) != 1 || waits(logs, second.blockchainID) != 0 ||
		!strings.Contains(logs.String(), "code=history_checkpoint_unavailable wallets=2") {
		t.Fatalf("the pass logged, want one wait naming the stale network and its two wallets:\n%s", logs)
	}
}

// What the enrollment pass logged, as the text handler writes it; tests that read it run one at a time.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// The waits the log names for one network.
func waits(logs *bytes.Buffer, network uuid.UUID) int {
	return strings.Count(logs.String(), `msg="history enrollment waits" blockchain_id=`+network.String())
}

func TestASuccessfulEnrollmentClearsTheFailureBudget(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	wallet := fixture.seedWallet(t, "recovers", time.Now().UTC().Add(-time.Hour), 1)
	const spent = 3
	// Three earlier failed passes, as recordEnrollmentFailure leaves them.
	if err := fixture.db.Exec(`
		UPDATE deposit_wallets
		   SET history_enrollment_attempts = ?, updated_at = clock_timestamp()
		 WHERE id = ?`, spent, wallet).Error; err != nil {
		t.Fatal(err)
	}
	enqueuer := fixture.enqueuer(t)
	if state := fixture.state(t, wallet); state.Attempts != spent {
		t.Fatalf("before recovery the wallet is %#v, want %d spent attempts", state, spent)
	}
	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	)
	if err != nil || result.Processed != 1 {
		t.Fatalf("recovered enrollment = %#v, %v", result, err)
	}
	state := fixture.state(t, wallet)
	if state.Jobs == 0 {
		t.Fatalf("the recovered wallet was never enrolled: %#v", state)
	}
	if state.Attempts != 0 {
		t.Fatalf("the enrolled wallet kept %d attempts, which the next cycle would spend", state.Attempts)
	}
}

// drainProbeAdapter fails on purpose: a recorded retry on a real job proves the drain half ran.
type drainProbeAdapter struct {
	key    historybackfill.AdapterKey
	called atomic.Int64
}

func (a *drainProbeAdapter) Key() historybackfill.AdapterKey { return a.key }

func (a *drainProbeAdapter) FetchPage(
	context.Context, historybackfill.Job,
) (historybackfill.Page, error) {
	a.called.Add(1)
	return historybackfill.Page{}, &historybackfill.SafeError{
		Code:          "history_drain_probe",
		PublicMessage: "Wallet history synchronization is temporarily unavailable.",
		Retryable:     true,
	}
}

func TestTheHistoryTaskDrainsEvenWhenAnEnrollmentAttemptFails(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	base := time.Now().UTC().Add(-time.Hour)
	fixture.seedWallet(t, "poisoned", base, 0)
	healthy := fixture.seedWallet(t, "healthy", base.Add(time.Second), 1)

	writer, err := canonical.NewWriter(fixture.db)
	if err != nil {
		t.Fatalf("construct canonical writer: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("construct history page writer: %v", err)
	}
	store, err := historybackfill.NewSQLStore(fixture.db, pageWriter)
	if err != nil {
		t.Fatalf("construct history store: %v", err)
	}
	native, _ := evmStreamKeys(fixture.blockchainID)
	adapter := &drainProbeAdapter{key: native}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("construct history registry: %v", err)
	}
	config := historybackfill.DefaultConfig()
	config.WorkerID = "drain-probe"
	config.LeaseDuration = 10 * time.Second
	config.HeartbeatPeriod = 2 * time.Second
	config.AttemptTimeout = 5 * time.Second
	config.ShutdownBudget = time.Second
	worker, err := historybackfill.NewWorker(store, registry, config)
	if err != nil {
		t.Fatalf("construct history worker: %v", err)
	}

	err = historybackfill.DrainWithEnrollment(
		context.Background(), fixture.db, fixture.enqueuer(t), worker,
		[]uuid.UUID{fixture.blockchainID}, 5,
	)
	if err == nil {
		t.Fatal("the task hid both an enrollment failure and a delivery failure")
	}
	if !strings.Contains(err.Error(), "history_assets_unavailable") {
		t.Fatalf("task error lost the enrollment reason: %v", err)
	}
	if !strings.Contains(err.Error(), "history_drain_probe") {
		t.Fatalf("task error lost the delivery reason: %v", err)
	}
	if adapter.called.Load() != 1 {
		t.Fatalf("the drain ran %d times: an enrollment failure starved the queue",
			adapter.called.Load())
	}

	var attempts int
	if err := fixture.db.Raw(`
		SELECT attempt_count FROM history_backfill_jobs
		WHERE deposit_wallet_id = ? AND stream = ?
	`, healthy, native.Stream).Scan(&attempts).Error; err != nil {
		t.Fatalf("read the delivered job: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("delivered job attempt_count = %d, want the drain's single recorded failure", attempts)
	}
}

// The deposit wallet beside it is still enrolled: the refusal is scoped to the row with no floor.
func TestAMainWalletOnAnUncertifiableProviderIsRecordedNotWalked(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	base := time.Now().UTC().Add(-time.Hour)
	deposit := fixture.seedWallet(t, "deposit", base, 1)
	mainWalletID := uuid.New()
	mustCreate(t, fixture.db, &models.Wallet{
		ID: mainWalletID, Address: "0x" + strings.Repeat("33", 20), MetaID: fixture.metaID,
		DerivationIndex: 0, DerivationPath: "m/44'/60'/0'/0/0",
	})

	result, err := fixture.enqueuer(t).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	if result.Processed != 1 || result.Remaining != 0 {
		t.Fatalf("enrollment pass = %+v, want the deposit wallet processed and nothing remaining", result)
	}
	if state := fixture.state(t, deposit); state.SyncStatus != "pending" || state.Jobs == 0 {
		t.Fatalf("deposit wallet = %+v, want enrolled with a job", state)
	}

	var main struct {
		Status string  `gorm:"column:history_sync_status"`
		Code   *string `gorm:"column:history_sync_failure_code"`
		Jobs   int64   `gorm:"column:jobs"`
	}
	if err := fixture.db.Raw(`
		SELECT meta.history_sync_status, meta.history_sync_failure_code,
		       (SELECT COUNT(*) FROM history_backfill_jobs WHERE wallet_id = ?) AS jobs
		FROM wallet_meta AS meta WHERE meta.id = ?
	`, mainWalletID, fixture.metaID).Scan(&main).Error; err != nil {
		t.Fatalf("read wallet_meta: %v", err)
	}
	if main.Jobs != 0 {
		t.Fatalf("the main wallet got %d history job(s) on a provider that cannot certify it", main.Jobs)
	}
	if main.Status != "failed" || main.Code == nil || *main.Code != historybackfill.MainWalletUncertifiableCode {
		t.Fatalf("wallet_meta = %+v, want 'failed' with code %s",
			main, historybackfill.MainWalletUncertifiableCode)
	}
}
