package historybackfill_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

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

var enrollmentProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type enrollmentFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	coinID       uuid.UUID
	assetID      uuid.UUID
	metaID       uuid.UUID
	index        uint32
}

// newEnrollmentFixture seeds one EVM network with a healthy live checkpoint —
// the state in which enrollment is supposed to succeed, so a wallet that still
// fails fails for its own reason and not the network's.
func newEnrollmentFixture(t *testing.T) *enrollmentFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	mustCreate(t, db, &models.Coin{
		ID: coinID, Code: "enroll-" + uuid.NewString(), Name: "Enrollment asset",
		Symbol: "ENR", IsActive: true,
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
			Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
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
	})
	verifiedPosition := int64(1)
	mustCreate(t, db, &models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition, Verification: datatypes.JSON([]byte(`{"test":true}`)),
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
	mustCreate(t, db, &models.WalletMeta{
		ID: metaID, MainWallet: "0x" + strings.Repeat("33", 20), BlockchainID: blockchainID,
	})
	return &enrollmentFixture{
		db: db, blockchainID: blockchainID, coinID: coinID,
		assetID: assetID, metaID: metaID,
	}
}

// seedWallet creates one active deposit wallet at history_sync_status='pending'.
// assetRevision <= 0 means the wallet has no requested assets at all.
func (f *enrollmentFixture) seedWallet(t *testing.T, label string, createdAt time.Time, assetRevision int64) uuid.UUID {
	t.Helper()
	f.index++
	walletID := uuid.New()
	address := fmt.Sprintf("0x%040x", f.index)
	mustCreate(t, f.db, &models.Wallet{
		ID: walletID, Address: address, MetaID: f.metaID, Index: f.index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.index),
	})
	addressCopy, typeCopy := address, "evm_hex"
	mustCreate(t, f.db, &models.DepositWallet{
		ID: walletID, ProjectID: enrollmentProjectID, BlockchainID: f.blockchainID,
		WalletID: &walletID, ExternalID: label + "-" + walletID.String(),
		RequestedAddressType: "evm_hex", ActualAddressType: &typeCopy, Address: &addressCopy,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, RequestedBy: "enrollment-test",
		CompletedAt: &createdAt, CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	if assetRevision > 0 {
		mustCreate(t, f.db, &models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: f.blockchainID,
			ChainAssetID: f.assetID, AllowlistRevision: assetRevision, CreatedAt: createdAt,
		})
	}
	return walletID
}

func (f *enrollmentFixture) enqueuer(t *testing.T) *historybackfill.ActivationEnqueuer {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		historybackfill.EVMActivationPlan(f.blockchainID, time.Minute, 4),
	)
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
	Error          *string `gorm:"column:history_enrollment_error"`
	ErrorAt        *time.Time
	Jobs           int64
}

func (f *enrollmentFixture) state(t *testing.T, walletID uuid.UUID) enrollmentState {
	t.Helper()
	var state enrollmentState
	if err := f.db.Raw(`
		SELECT history_sync_status, history_sync_failure_code, history_sync_failure_message,
		       history_enrollment_attempts, history_enrollment_error,
		       history_enrollment_error_at AS error_at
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

// TestOnePoisonedWalletCannotStarveTheEnrollmentQueue is the head-of-line case.
//
// The poisoned wallet is the OLDEST, so it is the one the scan selects first,
// which is exactly the arrangement that used to abort the pass before any other
// wallet was reached — pass after pass, with every wallet behind it left at
// history_sync_status='pending' and therefore permanently unsweepable.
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
	if state.Error == nil || !strings.Contains(*state.Error, "history_assets_unavailable") {
		t.Fatalf("poisoned wallet operator evidence = %v", state.Error)
	}
	// The budget is reset by the failed transition so `fiatless history-resume`,
	// which only moves the row back to 'pending', is not a no-op.
	if state.Attempts != 0 {
		t.Fatalf("poisoned wallet kept %d attempts after failing", state.Attempts)
	}

	// It is out of the pending set, so the next pass has nothing left to do.
	next, err := fixture.enqueuer(t).EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	)
	if err != nil || next.Processed != 0 || next.Remaining != 0 {
		t.Fatalf("second pass = %#v, %v", next, err)
	}
}

// TestATransientEnrollmentFailureIsBoundedNotImmediatelyTerminal covers the
// other half: a wallet waiting on a condition that can change is deferred, not
// failed, until the bound is spent — and then it becomes an operable row rather
// than a silent 'pending' one nothing will ever pick up again.
func TestATransientEnrollmentFailureIsBoundedNotImmediatelyTerminal(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	waiting := fixture.seedWallet(t, "waiting", time.Now().UTC().Add(-time.Hour), 1)
	// A stale live checkpoint is the canonical retryable reason: the scanner
	// recovering is exactly the change a retry is waiting for.
	if err := fixture.db.Exec(
		`UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
		fixture.blockchainID,
	).Error; err != nil {
		t.Fatal(err)
	}

	enqueuer := fixture.enqueuer(t)
	for pass := 1; pass < historybackfill.DefaultEnrollmentMaxAttempts; pass++ {
		if _, err := enqueuer.EnqueueExistingWallets(
			context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
		); err == nil || !strings.Contains(err.Error(), "history_checkpoint_unavailable") {
			t.Fatalf("pass %d error = %v", pass, err)
		}
		state := fixture.state(t, waiting)
		if state.SyncStatus != "pending" || state.Attempts != pass {
			t.Fatalf("after pass %d the waiting wallet is %#v, want pending with %d attempts",
				pass, state, pass)
		}
		if state.Error == nil || state.ErrorAt == nil {
			t.Fatalf("after pass %d the waiting wallet recorded no reason: %#v", pass, state)
		}
	}

	if _, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err == nil {
		t.Fatal("the final pass silently accepted a wallet it cannot enroll")
	}
	state := fixture.state(t, waiting)
	if state.SyncStatus != "failed" || state.Attempts != 0 {
		t.Fatalf("exhausted wallet = %#v, want the failed transition with a reset budget", state)
	}
	if state.FailureCode == nil || *state.FailureCode != "history_checkpoint_unavailable" {
		t.Fatalf("exhausted wallet failure code = %v", state.FailureCode)
	}
	if state.Jobs != 0 {
		t.Fatalf("exhausted wallet created %d jobs", state.Jobs)
	}

	// Operable: the transition `fiatless history-resume` performs returns the
	// row to the queue with a fresh budget rather than to a state the scan
	// skips forever.
	if err := fixture.db.Exec(`
		UPDATE deposit_wallets
		SET history_sync_status = 'pending', history_sync_failure_code = NULL,
		    history_sync_failure_message = NULL, history_sync_failure_retryable = NULL,
		    updated_at = clock_timestamp()
		WHERE id = ? AND history_sync_status = 'failed'
	`, waiting).Error; err != nil {
		t.Fatalf("resume the failed wallet: %v", err)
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
		t.Fatalf("resumed enrollment = %#v, %v", result, err)
	}
	if state := fixture.state(t, waiting); state.Jobs == 0 {
		t.Fatalf("the resumed wallet was never enrolled: %#v", state)
	}
}

// TestASuccessfulEnrollmentClearsTheFailureBudget closes the accumulation hole.
//
// history_enrollment_attempts is a CONSECUTIVE-failure count, but only the
// failed transition ever reset it. A wallet that needed three passes and then
// enrolled kept those three: when its job later failed and `fiatless
// history-resume` returned the row to 'pending', the next cycle started with
// three attempts already spent and the wallet could be failed by a single
// transient reason it should have survived.
func TestASuccessfulEnrollmentClearsTheFailureBudget(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	wallet := fixture.seedWallet(t, "recovers", time.Now().UTC().Add(-time.Hour), 1)
	if err := fixture.db.Exec(
		`UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
		fixture.blockchainID,
	).Error; err != nil {
		t.Fatal(err)
	}

	enqueuer := fixture.enqueuer(t)
	const spent = 3
	for pass := 1; pass <= spent; pass++ {
		if _, err := enqueuer.EnqueueExistingWallets(
			context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
		); err == nil || !strings.Contains(err.Error(), "history_checkpoint_unavailable") {
			t.Fatalf("pass %d error = %v", pass, err)
		}
	}
	if state := fixture.state(t, wallet); state.Attempts != spent || state.Error == nil {
		t.Fatalf("before recovery the wallet is %#v, want %d spent attempts with a reason", state, spent)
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
		t.Fatalf("recovered enrollment = %#v, %v", result, err)
	}
	state := fixture.state(t, wallet)
	if state.Jobs == 0 {
		t.Fatalf("the recovered wallet was never enrolled: %#v", state)
	}
	if state.Attempts != 0 {
		t.Fatalf("the enrolled wallet kept %d attempts, which the next cycle would spend", state.Attempts)
	}
	if state.Error != nil || state.ErrorAt != nil {
		t.Fatalf("the enrolled wallet still reads as failed: %v at %v", state.Error, state.ErrorAt)
	}
}

// drainProbeAdapter is the provider boundary. It fails on purpose: a recorded
// retry on a real job row is the evidence that the drain half of the task ran.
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

// TestTheHistoryTaskDrainsEvenWhenAnEnrollmentAttemptFails is the shared task
// body every chain now runs, including EVM.
//
// The EVM task used to call EnqueueExistingWallets and return its error before
// reaching the worker, so one wallet that could never be enrolled stopped every
// already-created job on every EVM network from being delivered a page — not
// slowly, not sometimes, but on every cycle for as long as that wallet existed.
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
	adapter := &drainProbeAdapter{key: historybackfill.AdapterKey{
		BlockchainID: fixture.blockchainID, Provider: "etherscan_v2", Stream: "evm_txlist",
	}}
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
		WHERE deposit_wallet_id = ? AND stream = 'evm_txlist'
	`, healthy).Scan(&attempts).Error; err != nil {
		t.Fatalf("read the delivered job: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("delivered job attempt_count = %d, want the drain's single recorded failure", attempts)
	}
}

// TestAMainWalletOnAnUncertifiableProviderIsRecordedNotWalked is the other
// half of migration 17's enrollment: Etherscan cannot certify an address it
// did not allocate (evm/terminal_verifier.go refuses a NULL floor), so the
// EVM plan says so and the main wallet is recorded uncertifiable on
// wallet_meta -- with a code an operator can read -- rather than given a job
// whose walk must fail. The console shows the balance as partial either way;
// this is the difference between "partial, and here is why" and a wasted
// Etherscan walk ending in a failure that blames a missing deposit wallet.
//
// The deposit wallet beside it is enrolled as before: the refusal is scoped
// to the row with no floor, not to the network.
func TestAMainWalletOnAnUncertifiableProviderIsRecordedNotWalked(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	base := time.Now().UTC().Add(-time.Hour)
	deposit := fixture.seedWallet(t, "deposit", base, 1)
	mainWalletID := uuid.New()
	mustCreate(t, fixture.db, &models.Wallet{
		ID: mainWalletID, Address: "0x" + strings.Repeat("33", 20), MetaID: fixture.metaID,
		Index: 0, DerivationPath: "m/44'/60'/0'/0/0",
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
		Status    string  `gorm:"column:history_sync_status"`
		Code      *string `gorm:"column:history_sync_failure_code"`
		Retryable *bool   `gorm:"column:history_sync_failure_retryable"`
		Jobs      int64   `gorm:"column:jobs"`
	}
	if err := fixture.db.Raw(`
		SELECT meta.history_sync_status, meta.history_sync_failure_code,
		       meta.history_sync_failure_retryable,
		       (SELECT COUNT(*) FROM history_backfill_jobs WHERE wallet_id = ?) AS jobs
		FROM wallet_meta AS meta WHERE meta.id = ?
	`, mainWalletID, fixture.metaID).Scan(&main).Error; err != nil {
		t.Fatalf("read wallet_meta: %v", err)
	}
	if main.Jobs != 0 {
		t.Fatalf("the main wallet got %d history job(s) on a provider that cannot certify it", main.Jobs)
	}
	if main.Status != "failed" || main.Code == nil || *main.Code != historybackfill.MainWalletUncertifiableCode ||
		main.Retryable == nil || *main.Retryable {
		t.Fatalf("wallet_meta = %+v, want 'failed' with code %s and not retryable",
			main, historybackfill.MainWalletUncertifiableCode)
	}
}
