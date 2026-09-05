package walletallocation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/core"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var workerTestProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type derivedWallet struct {
	index   uint32
	address string
}

type workerFixture struct {
	db        *gorm.DB
	coinID    uuid.UUID
	networkID uuid.UUID
	manager   *core.Manager[*derivedWallet, string]
}

func newWorkerFixture(t *testing.T) workerFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "worker-coin-" + uuid.NewString(), Name: "Worker coin", Symbol: "WRK", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed worker coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "worker-chain-" + uuid.NewString(), Name: "Worker chain",
		Symbol: "WRK", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed worker chain: %v", err)
	}
	networkID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: "Worker network", Symbol: "WRK",
		Network: models.BlockchainNetwork("WORKER_TEST_" + uuid.NewString()),
	}).Error; err != nil {
		t.Fatalf("seed worker blockchain: %v", err)
	}

	repos := repositories.NewRepositories(db)
	prefix := "worker-" + networkID.String() + "-"
	manager := core.New(core.Driver[*derivedWallet, string]{
		Repos: repos, BlockchainID: networkID,
		DerivationPath: func(index uint32) string { return fmt.Sprintf("m/test/%d", index) },
		Derive: func(index uint32) (*derivedWallet, error) {
			return &derivedWallet{index: index, address: fmt.Sprintf("%s%d", prefix, index)}, nil
		},
		AddressOf:    func(wallet *derivedWallet) string { return wallet.address },
		ParseAddress: func(address string) (string, error) { return address, nil },
	})
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize worker wallet manager: %v", err)
	}
	return workerFixture{db: db, coinID: coinID, networkID: networkID, manager: manager}
}

func (f workerFixture) seedRequestedAsset(t *testing.T, walletID uuid.UUID, standard models.AssetStandard) uuid.UUID {
	// An XRPL issued currency is shaped differently from every other standard:
	// its amounts are decimal rather than integer-scaled, its key spells the
	// (currency, issuer) pair, and its issuer must be approved first. The schema
	// enforces all three, so a fixture that ignores them is refused.
	decimals := 6
	assetKey := string(standard) + ":" + uuid.NewString()
	amountModel := ledger.AmountModelAtomicInteger
	decimalsPtr := &decimals
	identity := datatypes.JSON([]byte(`{"test":true}`))
	if standard == models.AssetStandardXRPLIssued {
		const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		assetKey = "xrpl:USD:" + issuer
		amountModel = ledger.AmountModelXRPLDecimal
		decimalsPtr = nil
		identity = datatypes.JSON([]byte(`{"currency":"USD","issuer":"` + issuer + `"}`))
		if err := f.db.Exec(`
			INSERT INTO xrpl_supported_issuers (
				blockchain_id, issuer_address, requires_authorization,
				approved_by, reason, created_at
			) VALUES (?, ?, false, 'wallet-allocation-fixture', 'fixture', now())
			ON CONFLICT DO NOTHING
		`, f.networkID, issuer).Error; err != nil {
			t.Fatalf("approve the fixture's XRPL issuer: %v", err)
		}
	}
	t.Helper()
	now := databaseTime(time.Now())
	if err := f.db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: f.networkID, Revision: 1, Manifest: datatypes.JSON([]byte(`[]`)),
		AssetCount: 0, ContentHash: "sha256:wallet-worker-" + uuid.NewString(),
		CreatedBy: "wallet-worker-test", ActivatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wallet asset allowlist: %v", err)
	}
	assetID := uuid.New()
	asset := models.CanonicalAsset{
		ID: assetID, CoinID: f.coinID, BlockchainID: f.networkID,
		AssetKey: assetKey, Standard: standard,
		AmountModel: amountModel, Decimals: decimalsPtr,
		Identity: identity, RegisteredRevision: 1,
	}
	if err := f.db.Omit(clause.Associations).Create(&asset).Error; err != nil {
		t.Fatalf("seed requested chain asset: %v", err)
	}
	verifiedPosition := int64(1)
	state := models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: f.networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verifiedPosition,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}
	if err := f.db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatalf("seed requested chain asset state: %v", err)
	}
	requested := models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: f.networkID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	}
	if err := f.db.Omit(clause.Associations).Create(&requested).Error; err != nil {
		t.Fatalf("seed requested wallet asset: %v", err)
	}
	return assetID
}

func (f workerFixture) seedJob(t *testing.T, addressType string, maxAttempts int, readyAt time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	readyAt = databaseTime(readyAt)
	job := models.DepositWallet{
		ID: id, ProjectID: workerTestProjectID, BlockchainID: f.networkID,
		ExternalID: "worker-command-" + id.String(), RequestedAddressType: addressType,
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: maxAttempts, NextAttemptAt: &readyAt, RequestedBy: "worker-test",
		CreatedAt: readyAt.Add(-time.Second), UpdatedAt: readyAt.Add(-time.Second),
	}
	if err := f.db.Omit(clause.Associations).Create(&job).Error; err != nil {
		t.Fatalf("seed deposit wallet allocation: %v", err)
	}
	return id
}

func newFixtureWorker(t *testing.T, fixture workerFixture, addressType string, config Config, create ManagerCreateFunc) (*Worker, *SQLStore) {
	t.Helper()
	allocator, err := NewManagerAllocator(fixture.networkID, addressType, create)
	if err != nil {
		t.Fatalf("create manager allocator: %v", err)
	}
	registry, err := NewRegistry(allocator)
	if err != nil {
		t.Fatalf("create allocator registry: %v", err)
	}
	store, err := NewSQLStore(fixture.db)
	if err != nil {
		t.Fatalf("create allocation store: %v", err)
	}
	worker, err := NewWorker(store, registry, config)
	if err != nil {
		t.Fatalf("create allocation worker: %v", err)
	}
	return worker, store
}

func managerCreate(manager *core.Manager[*derivedWallet, string]) ManagerCreateFunc {
	return func(ctx context.Context, id uuid.UUID) (string, error) {
		wallet, err := manager.CreateWalletWithID(ctx, id)
		if err != nil {
			return "", err
		}
		return wallet.address, nil
	}
}

func TestCreateWalletWithIDRecoversCrashWithoutSecondIndex(t *testing.T) {
	fixture := newWorkerFixture(t)
	reservedID := uuid.New()

	first, err := fixture.manager.CreateWalletWithID(context.Background(), reservedID)
	if err != nil {
		t.Fatalf("create reserved wallet: %v", err)
	}
	var firstRecord models.Wallet
	if err := fixture.db.First(&firstRecord, "id = ?", reservedID).Error; err != nil {
		t.Fatalf("load first reserved wallet: %v", err)
	}
	var metaBefore models.WalletMeta
	if err := fixture.db.First(&metaBefore, "id = ?", firstRecord.MetaID).Error; err != nil {
		t.Fatalf("load wallet metadata before recovery: %v", err)
	}

	// Simulate a process crash after the legacy wallet insert but before the
	// deposit_wallet attachment. A retry must recover the same row and index.
	recovered, err := fixture.manager.CreateWalletWithID(context.Background(), reservedID)
	if err != nil {
		t.Fatalf("recover reserved wallet: %v", err)
	}
	var metaAfter models.WalletMeta
	if err := fixture.db.First(&metaAfter, "id = ?", firstRecord.MetaID).Error; err != nil {
		t.Fatalf("load wallet metadata after recovery: %v", err)
	}
	var count int64
	if err := fixture.db.Model(&models.Wallet{}).Where("id = ?", reservedID).Count(&count).Error; err != nil {
		t.Fatalf("count reserved wallets: %v", err)
	}
	if count != 1 || recovered.address != first.address || recovered.index != first.index || metaAfter.LastIndex != metaBefore.LastIndex {
		t.Fatalf("recovery allocated again: count=%d first=%#v recovered=%#v index before/after=%d/%d",
			count, first, recovered, metaBefore.LastIndex, metaAfter.LastIndex)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fixture.manager.CreateWalletWithID(cancelled, uuid.New()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled allocation error = %v, want context cancellation", err)
	}
}

func TestCreateWalletWithIDFailsClosedOnManagerCollision(t *testing.T) {
	first := newWorkerFixture(t)
	reservedID := uuid.New()
	if _, err := first.manager.CreateWalletWithID(context.Background(), reservedID); err != nil {
		t.Fatalf("create first manager wallet: %v", err)
	}

	// Build a second initialized manager over another wallet_meta on the same DB.
	secondNetworkID := uuid.New()
	var blockchain models.Blockchain
	if err := first.db.First(&blockchain, "id = ?", first.networkID).Error; err != nil {
		t.Fatal(err)
	}
	blockchain.ID = secondNetworkID
	blockchain.Network = models.BlockchainNetwork("WORKER_COLLISION_" + uuid.NewString()[:8])
	blockchain.CreatedAt = time.Time{}
	blockchain.UpdatedAt = time.Time{}
	if err := first.db.Omit(clause.Associations).Create(&blockchain).Error; err != nil {
		t.Fatalf("seed collision network: %v", err)
	}
	repos := repositories.NewRepositories(first.db)
	second := core.New(core.Driver[*derivedWallet, string]{
		Repos: repos, BlockchainID: secondNetworkID,
		DerivationPath: func(index uint32) string { return fmt.Sprintf("m/collision/%d", index) },
		Derive: func(index uint32) (*derivedWallet, error) {
			return &derivedWallet{index: index, address: fmt.Sprintf("collision-%d", index)}, nil
		},
		AddressOf:    func(wallet *derivedWallet) string { return wallet.address },
		ParseAddress: func(address string) (string, error) { return address, nil },
	})
	if err := second.Init(); err != nil {
		t.Fatalf("initialize collision manager: %v", err)
	}
	if _, err := second.CreateWalletWithID(context.Background(), reservedID); err == nil || !strings.Contains(err.Error(), "different wallet manager") {
		t.Fatalf("manager collision error = %v", err)
	}
}

func TestWorkerCompletesAllocationWithLeaseAndOutbox(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "test_address", 3, now)
	config := defaultConfig()
	config.WorkerID = "worker-complete"
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, managerCreate(fixture.manager))
	processed, err := worker.RunOnce(context.Background())
	if err != nil || !processed {
		t.Fatalf("run allocation: processed=%v err=%v", processed, err)
	}
	var wallet models.DepositWallet
	if err := fixture.db.First(&wallet, "id = ?", jobID).Error; err != nil {
		t.Fatalf("load completed allocation: %v", err)
	}
	if wallet.Status != models.DepositWalletStatusActive || wallet.WalletID == nil || *wallet.WalletID != jobID ||
		wallet.Address == nil || wallet.ActualAddressType == nil || *wallet.ActualAddressType != "test_address" ||
		wallet.AttemptCount != 1 || wallet.LeaseOwner != nil || wallet.LeaseExpiresAt != nil || wallet.RoutingTag != nil {
		t.Fatalf("completed deposit wallet = %#v", wallet)
	}
	var legacy models.Wallet
	if err := fixture.db.First(&legacy, "id = ?", jobID).Error; err != nil {
		t.Fatalf("reserved legacy wallet missing: %v", err)
	}
	if legacy.Address != *wallet.Address {
		t.Fatalf("legacy/public addresses differ: %s / %s", legacy.Address, *wallet.Address)
	}
	assertEventTypes(t, fixture.db, jobID, "wallet.allocation.started", "wallet.activated")
}

func TestCompletionIsIdempotentAndRollsBackWithoutOutbox(t *testing.T) {
	t.Run("idempotent replay", func(t *testing.T) {
		fixture := newWorkerFixture(t)
		now := databaseTime(time.Now())
		jobID := fixture.seedJob(t, "test_address", 3, now)
		store, _ := NewSQLStore(fixture.db)
		job, err := store.Claim(context.Background(), "idempotent-completer", []uuid.UUID{fixture.networkID}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		address, err := managerCreate(fixture.manager)(context.Background(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		allocation := Allocation{WalletID: jobID, Address: address, ActualAddressType: "test_address"}
		if err := store.Complete(context.Background(), *job, allocation); err != nil {
			t.Fatalf("complete allocation: %v", err)
		}
		if err := store.Complete(context.Background(), *job, allocation); err != nil {
			t.Fatalf("idempotent completion replay: %v", err)
		}
		assertEventTypes(t, fixture.db, jobID, "wallet.allocation.started", "wallet.activated")
	})

	t.Run("outbox conflict rolls back activation", func(t *testing.T) {
		fixture := newWorkerFixture(t)
		now := databaseTime(time.Now())
		jobID := fixture.seedJob(t, "test_address", 3, now)
		store, _ := NewSQLStore(fixture.db)
		job, err := store.Claim(context.Background(), "rollback-completer", []uuid.UUID{fixture.networkID}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		address, err := managerCreate(fixture.manager)(context.Background(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		// Seed the exact terminal dedupe key so the transactional outbox insert
		// fails after the UPDATE. PostgreSQL must roll the status update back.
		if err := appendTransitionEvent(fixture.db, *job, "wallet.activated", "terminal", "active", now); err != nil {
			t.Fatalf("seed conflicting outbox identity: %v", err)
		}
		allocation := Allocation{WalletID: jobID, Address: address, ActualAddressType: "test_address"}
		if err := store.Complete(context.Background(), *job, allocation); err == nil {
			t.Fatal("completion unexpectedly succeeded with conflicting outbox event")
		}
		var stillAllocating models.DepositWallet
		if err := fixture.db.First(&stillAllocating, "id = ?", jobID).Error; err != nil {
			t.Fatal(err)
		}
		if stillAllocating.Status != models.DepositWalletStatusAllocating || stillAllocating.WalletID != nil || stillAllocating.CompletedAt != nil {
			t.Fatalf("activation escaped failed outbox transaction: %#v", stillAllocating)
		}
	})
}

func TestWorkerRecoversExpiredLeaseAfterWalletInsert(t *testing.T) {
	fixture := newWorkerFixture(t)
	startedAt := databaseTime(time.Now().Add(-time.Minute))
	jobID := fixture.seedJob(t, "test_address", 4, startedAt)
	store, err := NewSQLStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	firstLease, err := store.Claim(context.Background(), "crashed-replica", []uuid.UUID{fixture.networkID}, 10*time.Second)
	if err != nil {
		t.Fatalf("claim first lease: %v", err)
	}
	created, err := fixture.manager.CreateWalletWithID(context.Background(), firstLease.ID)
	if err != nil {
		t.Fatalf("persist wallet before simulated crash: %v", err)
	}
	var recordBefore models.Wallet
	if err := fixture.db.First(&recordBefore, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	var metaBefore models.WalletMeta
	if err := fixture.db.First(&metaBefore, "id = ?", recordBefore.MetaID).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Exec(`
		UPDATE deposit_wallets
		SET lease_acquired_at = clock_timestamp() - interval '2 seconds',
			lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE id = ?
	`, jobID).Error; err != nil {
		t.Fatalf("expire crashed lease: %v", err)
	}

	config := defaultConfig()
	config.WorkerID = "replacement-replica"
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, managerCreate(fixture.manager))
	processed, err := worker.RunOnce(context.Background())
	if err != nil || !processed {
		t.Fatalf("recover expired allocation: processed=%v err=%v", processed, err)
	}

	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	var metaAfter models.WalletMeta
	if err := fixture.db.First(&metaAfter, "id = ?", recordBefore.MetaID).Error; err != nil {
		t.Fatal(err)
	}
	var walletCount int64
	if err := fixture.db.Model(&models.Wallet{}).Where("id = ?", jobID).Count(&walletCount).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.Status != models.DepositWalletStatusActive || deposit.AttemptCount != 2 ||
		deposit.Address == nil || *deposit.Address != created.address || walletCount != 1 ||
		metaAfter.LastIndex != metaBefore.LastIndex {
		t.Fatalf("crash recovery duplicated allocation: deposit=%#v count=%d last index=%d/%d",
			deposit, walletCount, metaBefore.LastIndex, metaAfter.LastIndex)
	}
	assertEventTypes(t, fixture.db, jobID,
		"wallet.allocation.started", "wallet.allocation.started", "wallet.activated",
	)
}

func TestStoreClaimsDistinctJobsAndEnforcesHeartbeatOwner(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	firstID := fixture.seedJob(t, "test_address", 3, now)
	secondID := fixture.seedJob(t, "test_address", 3, now)
	store, err := NewSQLStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	jobs := make(chan *Job, 2)
	errs := make(chan error, 2)
	for _, owner := range []string{"replica-a", "replica-b"} {
		owner := owner
		wg.Add(1)
		go func() {
			defer wg.Done()
			job, err := store.Claim(context.Background(), owner, []uuid.UUID{fixture.networkID}, time.Minute)
			jobs <- job
			errs <- err
		}()
	}
	wg.Wait()
	close(jobs)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent claim: %v", err)
		}
	}
	claimed := make(map[uuid.UUID]*Job)
	for job := range jobs {
		claimed[job.ID] = job
	}
	if len(claimed) != 2 || claimed[firstID] == nil || claimed[secondID] == nil {
		t.Fatalf("claimed jobs = %#v", claimed)
	}
	job := *claimed[firstID]
	wrongOwner := job
	wrongOwner.LeaseOwner = "not-the-owner"
	if err := store.Heartbeat(context.Background(), wrongOwner, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("wrong-owner heartbeat error = %v", err)
	}
	heartbeatStarted := time.Now().UTC()
	if err := store.Heartbeat(context.Background(), job, 2*time.Minute); err != nil {
		t.Fatalf("owner heartbeat: %v", err)
	}
	var extended time.Time
	if err := fixture.db.Table("deposit_wallets").Select("lease_expires_at").Where("id = ?", job.ID).Scan(&extended).Error; err != nil {
		t.Fatal(err)
	}
	if extended.Before(heartbeatStarted.Add(119*time.Second)) || extended.After(time.Now().UTC().Add(121*time.Second)) {
		t.Fatalf("heartbeat expiry = %s", extended)
	}
}

func TestWorkerSchedulesDeterministicRetryThenFailsTerminally(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "test_address", 2, now)
	config := defaultConfig()
	config.WorkerID = "retry-worker"
	config.RetryBaseDelay = 7 * time.Second
	config.RetryMaximumDelay = time.Minute
	unsafeCause := errors.New("rpc included secret=do-not-persist")
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, func(context.Context, uuid.UUID) (string, error) {
		return "", &SafeError{
			Code: "rpc_temporarily_unavailable", PublicMessage: "Wallet allocation is temporarily unavailable.",
			Retryable: true, Cause: unsafeCause,
		}
	})
	processed, err := worker.RunOnce(context.Background())
	if !processed || err == nil {
		t.Fatalf("first retry result: processed=%v err=%v", processed, err)
	}
	var retrying models.DepositWallet
	if err := fixture.db.First(&retrying, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if retrying.Status != models.DepositWalletStatusQueued || retrying.AttemptCount != 1 ||
		retrying.NextAttemptAt == nil || retrying.NextAttemptAt.Sub(retrying.UpdatedAt) != 7*time.Second ||
		retrying.FailureCode != nil || retrying.LastError == nil || strings.Contains(*retrying.LastError, "secret") {
		t.Fatalf("retry state = %#v", retrying)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("worker returned unsafe adapter cause: %v", err)
	}

	if err := fixture.db.Exec("UPDATE deposit_wallets SET next_attempt_at = clock_timestamp() WHERE id = ?", jobID).Error; err != nil {
		t.Fatalf("make retry immediately ready: %v", err)
	}
	processed, err = worker.RunOnce(context.Background())
	if !processed || err == nil {
		t.Fatalf("terminal attempt result: processed=%v err=%v", processed, err)
	}
	var failed models.DepositWallet
	if err := fixture.db.First(&failed, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if failed.Status != models.DepositWalletStatusFailed || failed.AttemptCount != 2 ||
		failed.FailureCode == nil || *failed.FailureCode != "wallet_allocation_attempts_exhausted" ||
		failed.FailureMessage == nil || strings.Contains(*failed.FailureMessage, "secret") ||
		failed.FailureRetryable == nil || *failed.FailureRetryable || failed.CompletedAt == nil {
		t.Fatalf("terminal state = %#v", failed)
	}
	assertEventTypes(t, fixture.db, jobID,
		"wallet.allocation.started", "wallet.allocation.retry_scheduled",
		"wallet.allocation.started", "wallet.allocation.failed",
	)
}

func TestWorkerFailsClosedOnAddressTypeMismatch(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "p2pkh", 3, now)
	config := defaultConfig()
	config.WorkerID = "address-type-worker"
	var createCalls int
	worker, _ := newFixtureWorker(t, fixture, "p2tr", config, func(context.Context, uuid.UUID) (string, error) {
		createCalls++
		return "unexpected", nil
	})
	processed, err := worker.RunOnce(context.Background())
	if !processed || err == nil {
		t.Fatalf("mismatch result: processed=%v err=%v", processed, err)
	}
	var failed models.DepositWallet
	if err := fixture.db.First(&failed, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if createCalls != 0 || failed.Status != models.DepositWalletStatusFailed ||
		failed.FailureCode == nil || *failed.FailureCode != "address_type_unavailable" {
		t.Fatalf("address mismatch did not fail closed: calls=%d row=%#v", createCalls, failed)
	}
}

func TestWorkerLeavesDisabledNetworkJobQueued(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	var enabledNetwork models.Blockchain
	if err := fixture.db.First(&enabledNetwork, "id = ?", fixture.networkID).Error; err != nil {
		t.Fatal(err)
	}
	disabledNetworkID := uuid.New()
	enabledNetwork.ID = disabledNetworkID
	enabledNetwork.Network = models.BlockchainNetwork("WORKER_DISABLED_" + uuid.NewString()[:8])
	enabledNetwork.CreatedAt = time.Time{}
	enabledNetwork.UpdatedAt = time.Time{}
	if err := fixture.db.Omit(clause.Associations).Create(&enabledNetwork).Error; err != nil {
		t.Fatalf("seed disabled worker network: %v", err)
	}
	jobID := uuid.New()
	readyAt := now
	job := models.DepositWallet{
		ID: jobID, ProjectID: workerTestProjectID, BlockchainID: disabledNetworkID,
		ExternalID: "disabled-command-" + jobID.String(), RequestedAddressType: "test_address",
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 3, NextAttemptAt: &readyAt, RequestedBy: "worker-test",
		CreatedAt: now.Add(-time.Second), UpdatedAt: now.Add(-time.Second),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&job).Error; err != nil {
		t.Fatalf("seed disabled network job: %v", err)
	}
	config := defaultConfig()
	config.WorkerID = "enabled-network-only"
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, managerCreate(fixture.manager))
	processed, err := worker.RunOnce(context.Background())
	if err != nil || processed {
		t.Fatalf("disabled network queue result: processed=%v err=%v", processed, err)
	}
	var untouched models.DepositWallet
	if err := fixture.db.First(&untouched, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if untouched.Status != models.DepositWalletStatusQueued || untouched.AttemptCount != 0 || untouched.FailureCode != nil {
		t.Fatalf("disabled network job was mutated: %#v", untouched)
	}
}

func TestCompletionRevalidatesPinnedAssetAndRecoversWhenRestored(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "test_address", 3, now)
	assetID := fixture.seedRequestedAsset(t, jobID, models.AssetStandardEVMERC20)
	if err := fixture.db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", assetID).Updates(map[string]any{
		"state": models.ChainAssetStateQuarantined, "reason_code": "worker_test_quarantine",
		"deposit_enabled": false, "withdraw_enabled": false, "sweep_enabled": false,
	}).Error; err != nil {
		t.Fatalf("quarantine requested asset: %v", err)
	}
	config := defaultConfig()
	config.WorkerID = "asset-revalidation-worker"
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, managerCreate(fixture.manager))
	processed, err := worker.RunOnce(context.Background())
	if !processed || err == nil {
		t.Fatalf("quarantined asset result: processed=%v err=%v", processed, err)
	}
	var queued models.DepositWallet
	if err := fixture.db.First(&queued, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if queued.Status != models.DepositWalletStatusQueued || queued.AttemptCount != 1 || queued.CompletedAt != nil {
		t.Fatalf("quarantined asset advertised active: %#v", queued)
	}
	var walletBefore models.Wallet
	if err := fixture.db.First(&walletBefore, "id = ?", jobID).Error; err != nil {
		t.Fatalf("reserved wallet side effect missing: %v", err)
	}
	var metaBefore models.WalletMeta
	if err := fixture.db.First(&metaBefore, "id = ?", walletBefore.MetaID).Error; err != nil {
		t.Fatal(err)
	}

	retryAt := databaseTime(time.Now().UTC().Add(time.Second))
	if err := fixture.db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", assetID).Updates(map[string]any{
		"state": models.ChainAssetStateActive, "reason_code": nil,
		"deposit_enabled": true, "updated_at": retryAt,
	}).Error; err != nil {
		t.Fatalf("restore requested asset: %v", err)
	}
	if err := fixture.db.Exec("UPDATE deposit_wallets SET next_attempt_at = clock_timestamp() WHERE id = ?", jobID).Error; err != nil {
		t.Fatalf("make restored asset retry ready: %v", err)
	}
	processed, err = worker.RunOnce(context.Background())
	if err != nil || !processed {
		t.Fatalf("restored asset result: processed=%v err=%v", processed, err)
	}
	var active models.DepositWallet
	if err := fixture.db.First(&active, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	var metaAfter models.WalletMeta
	if err := fixture.db.First(&metaAfter, "id = ?", walletBefore.MetaID).Error; err != nil {
		t.Fatal(err)
	}
	if active.Status != models.DepositWalletStatusActive || active.AttemptCount != 2 || metaAfter.LastIndex != metaBefore.LastIndex {
		t.Fatalf("restored asset allocation = %#v, index=%d/%d", active, metaBefore.LastIndex, metaAfter.LastIndex)
	}
	assertEventTypes(t, fixture.db, jobID,
		"wallet.allocation.started", "wallet.allocation.retry_scheduled",
		"wallet.allocation.started", "wallet.activated",
	)
}

func TestRequestedAssetValidationLocksConcurrentStateUpdate(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "test_address", 3, now)
	assetID := fixture.seedRequestedAsset(t, jobID, models.AssetStandardEVMERC20)

	validationTx := fixture.db.Begin()
	if validationTx.Error != nil {
		t.Fatal(validationTx.Error)
	}
	if err := validateRequestedAssetsForActivation(validationTx, jobID, fixture.networkID); err != nil {
		validationTx.Rollback()
		t.Fatalf("validate requested asset under lock: %v", err)
	}

	updateDone := make(chan error, 1)
	go func() {
		updateDone <- fixture.db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", assetID).Updates(map[string]any{
			"state": models.ChainAssetStateQuarantined, "reason_code": "concurrent_quarantine",
			"deposit_enabled": false, "withdraw_enabled": false, "sweep_enabled": false,
		}).Error
	}()
	select {
	case err := <-updateDone:
		validationTx.Rollback()
		t.Fatalf("chain asset update escaped activation lock: %v", err)
	case <-time.After(100 * time.Millisecond):
		// FOR SHARE conflicts with the non-key UPDATE as intended.
	}
	if err := validationTx.Rollback().Error; err != nil {
		t.Fatalf("release requested asset validation lock: %v", err)
	}
	select {
	case err := <-updateDone:
		if err != nil {
			t.Fatalf("chain asset update after lock release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chain asset update remained blocked after validation transaction ended")
	}
}

func TestCompletionBlocksUnimplementedAssetAccountActivation(t *testing.T) {
	for _, standard := range []models.AssetStandard{
		models.AssetStandardSolanaSPL,
		models.AssetStandardSolanaToken2022,
		models.AssetStandardXRPLIssued,
	} {
		t.Run(string(standard), func(t *testing.T) {
			fixture := newWorkerFixture(t)
			now := databaseTime(time.Now())
			jobID := fixture.seedJob(t, "test_address", 3, now)
			fixture.seedRequestedAsset(t, jobID, standard)
			config := defaultConfig()
			config.WorkerID = "asset-account-gate-" + string(standard)
			worker, _ := newFixtureWorker(t, fixture, "test_address", config, managerCreate(fixture.manager))
			processed, err := worker.RunOnce(context.Background())
			if !processed || err == nil {
				t.Fatalf("activation gate result: processed=%v err=%v", processed, err)
			}
			var failed models.DepositWallet
			if err := fixture.db.First(&failed, "id = ?", jobID).Error; err != nil {
				t.Fatal(err)
			}
			if failed.Status != models.DepositWalletStatusFailed || failed.FailureCode == nil ||
				*failed.FailureCode != "asset_account_activation_required" || failed.CompletedAt == nil {
				t.Fatalf("unimplemented activation was advertised ready: %#v", failed)
			}
			assertEventTypes(t, fixture.db, jobID, "wallet.allocation.started", "wallet.allocation.failed")
		})
	}
}

func TestWorkerFinalizesExpiredExhaustedLeaseWithoutAnotherAttempt(t *testing.T) {
	fixture := newWorkerFixture(t)
	now := databaseTime(time.Now())
	jobID := fixture.seedJob(t, "test_address", 1, now.Add(-time.Minute))
	leaseAcquired := now.Add(-30 * time.Second)
	leaseExpired := now.Add(-time.Second)
	if err := fixture.db.Model(&models.DepositWallet{}).Where("id = ?", jobID).Updates(map[string]any{
		"status": "allocating", "attempt_count": 1, "next_attempt_at": nil,
		"last_attempt_at": leaseAcquired, "lease_owner": "dead-replica",
		"lease_acquired_at": leaseAcquired, "lease_expires_at": leaseExpired,
		"updated_at": leaseAcquired,
	}).Error; err != nil {
		t.Fatalf("seed expired final lease: %v", err)
	}
	config := defaultConfig()
	config.WorkerID = "lease-reaper"
	var createCalls int
	worker, _ := newFixtureWorker(t, fixture, "test_address", config, func(context.Context, uuid.UUID) (string, error) {
		createCalls++
		return "unexpected", nil
	})
	processed, err := worker.RunOnce(context.Background())
	if err != nil || !processed {
		t.Fatalf("finalize expired lease: processed=%v err=%v", processed, err)
	}
	var failed models.DepositWallet
	if err := fixture.db.First(&failed, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if createCalls != 0 || failed.Status != models.DepositWalletStatusFailed ||
		failed.FailureCode == nil || *failed.FailureCode != "wallet_allocation_attempts_exhausted" {
		t.Fatalf("expired final lease = %#v, calls=%d", failed, createCalls)
	}
}

func TestConfigRegistryAndRetryBounds(t *testing.T) {
	config := defaultConfig()
	config.WorkerID = "bounds-worker"
	networkA, networkB := uuid.New(), uuid.New()
	a, _ := NewManagerAllocator(networkA, "a", func(context.Context, uuid.UUID) (string, error) { return "a", nil })
	b, _ := NewManagerAllocator(networkB, "b", func(context.Context, uuid.UUID) (string, error) { return "b", nil })
	registry, err := NewRegistry(b, a)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(&noopStore{}, registry, config)
	if err != nil {
		t.Fatal(err)
	}
	ids := registry.NetworkIDs()
	if len(ids) != 2 || ids[0].String() > ids[1].String() {
		t.Fatalf("registry ids not deterministic: %v", ids)
	}
	if got := worker.RetryDelay(1); got != DefaultRetryBaseDelay {
		t.Fatalf("attempt 1 delay = %s", got)
	}
	if got := worker.RetryDelay(100); got != DefaultRetryMaximumDelay {
		t.Fatalf("capped delay = %s", got)
	}
	invalid := config
	invalid.HeartbeatPeriod = invalid.LeaseDuration
	if err := invalid.Validate(); err == nil {
		t.Fatal("config accepted heartbeat equal to lease")
	}

	// Only the switch is loaded from the environment; the timings are the
	// package defaults, applied to the zero fields the loader leaves behind.
	loaded := Config{}
	if err := envconfig.Process(context.Background(), &loaded); err != nil {
		t.Fatalf("load worker environment config: %v", err)
	}
	if !loaded.Enabled || loaded.LeaseDuration != 0 {
		t.Fatalf("loaded worker config = %#v", loaded)
	}
	if err := loaded.Validate(); err != nil {
		t.Fatalf("the loaded switch alone must validate through the defaults: %v", err)
	}
	if got := loaded.withDefaults(); got.LeaseDuration != DefaultLeaseDuration ||
		got.HeartbeatPeriod != DefaultHeartbeatPeriod || got.RetryBaseDelay != DefaultRetryBaseDelay {
		t.Fatalf("defaulted worker config = %#v", got)
	}
}

type noopStore struct{}

func (*noopStore) Claim(context.Context, string, []uuid.UUID, time.Duration) (*Job, error) {
	return nil, ErrNoJob
}
func (*noopStore) Heartbeat(context.Context, Job, time.Duration) error { return nil }
func (*noopStore) Complete(context.Context, Job, Allocation) error     { return nil }
func (*noopStore) Retry(context.Context, Job, SafeError, time.Duration) error {
	return nil
}
func (*noopStore) Fail(context.Context, Job, SafeError) error { return nil }
func (*noopStore) FinalizeExhausted(context.Context, []uuid.UUID) (bool, error) {
	return false, nil
}

func assertEventTypes(t *testing.T, db *gorm.DB, walletID uuid.UUID, want ...string) {
	t.Helper()
	var got []string
	if err := db.Table("outbox_events").Where("aggregate_type = ? AND aggregate_id = ?", "deposit_wallet", walletID.String()).
		Order("occurred_at, created_at, id").Pluck("event_type", &got).Error; err != nil {
		t.Fatalf("load allocation outbox events: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("outbox event types = %v, want %v", got, want)
	}
	counts := make(map[string]int)
	for _, eventType := range got {
		counts[eventType]++
	}
	for _, eventType := range want {
		counts[eventType]--
	}
	for eventType, count := range counts {
		if count != 0 {
			t.Fatalf("outbox event types = %v, want %v (difference %s=%d)", got, want, eventType, count)
		}
	}
}

func defaultConfig() Config {
	return Config{
		Enabled:           true,
		LeaseDuration:     DefaultLeaseDuration,
		HeartbeatPeriod:   DefaultHeartbeatPeriod,
		PollPeriod:        DefaultPollPeriod,
		RetryBaseDelay:    DefaultRetryBaseDelay,
		RetryMaximumDelay: DefaultRetryMaximumDelay,
		AttemptTimeout:    DefaultAttemptTimeout,
	}
}
