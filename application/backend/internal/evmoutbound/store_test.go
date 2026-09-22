package evmoutbound

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	testSignerAddress = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	storeDestination  = "0x52908400098527886E0F7030069857D2E4169EE7"
	storeContract     = "0x1111111111111111111111111111111111111111"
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

type storeFixture struct {
	db            *gorm.DB
	store         *Store
	blockchainID  uuid.UUID
	nativeAssetID uuid.UUID
	tokenAssetID  uuid.UUID
	runtimeActive time.Time
	signerActive  time.Time
	withdrawalIDs []uuid.UUID
}

type fixtureOptions struct {
	withdrawals     int
	runtimeActivate time.Duration
	signerActivate  time.Duration
}

func seedStoreFixture(t *testing.T, options fixtureOptions) storeFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := databaseTime(t, db)
	createdAt := now.Add(-2 * time.Minute)

	nativeCoinID := uuid.New()
	createModel(t, db, &models.Coin{
		ID: nativeCoinID, Code: "store-native-" + uuid.NewString(), Name: "Store Ether",
		Symbol: "SETH", IsActive: true,
	})
	chainID := uuid.New()
	createModel(t, db, &models.Chain{
		ID: chainID, Code: "evm-8453", Name: "Store EVM", Symbol: "SETH",
		NativeCoinID: &nativeCoinID, IsActive: true,
	})
	blockchainID := uuid.New()
	createModel(t, db, &models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Store EVM Test", Symbol: "SETH",
		Network: models.BlockchainNetwork("STORE_TEST"),
	})
	createModel(t, db, &models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: "sha256:store-" + blockchainID.String(), CreatedBy: "evm-store-test",
		ActivatedAt: createdAt,
	})

	nativeDecimals := 18
	nativeAssetID := uuid.New()
	createModel(t, db, &models.CanonicalAsset{
		ID: nativeAssetID, CoinID: nativeCoinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &nativeDecimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
	})
	tokenCoinID := uuid.New()
	createModel(t, db, &models.Coin{
		ID: tokenCoinID, Code: "store-token-" + uuid.NewString(), Name: "Store Token",
		Symbol: "STKN", IsActive: true,
	})
	tokenDecimals := 6
	tokenAssetID := uuid.New()
	createModel(t, db, &models.CanonicalAsset{
		ID: tokenAssetID, CoinID: tokenCoinID, BlockchainID: blockchainID,
		AssetKey: "evm:erc20:" + storeContract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &tokenDecimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + storeContract + `"}`)),
		RegisteredRevision: 1,
	})
	verifiedPosition := int64(1)
	for _, assetID := range []uuid.UUID{nativeAssetID, tokenAssetID} {
		createModel(t, db, &models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: blockchainID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"test":true}`)),
		})
	}

	runtimeActive := now.Add(options.runtimeActivate)
	signerActive := now.Add(options.signerActivate)
	createModel(t, db, &models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "8453",
		ActivatedAt: runtimeActive, CreatedBy: "evm-store-test",
		ChangeReason: "test runtime identity", CreatedAt: createdAt,
	})
	createModel(t, db, &models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "evm-store-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: testSignerAddress,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: signerActive,
		CreatedBy: "evm-store-test", ChangeReason: "test signer binding", CreatedAt: createdAt,
	})
	seedHealthyEVMCheckpoint(t, db, blockchainID, 1, now)

	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("create EVM outbound store: %v", err)
	}
	fixture := storeFixture{
		db: db, store: store, blockchainID: blockchainID,
		nativeAssetID: nativeAssetID, tokenAssetID: tokenAssetID,
		runtimeActive: runtimeActive, signerActive: signerActive,
	}
	for range options.withdrawals {
		fixture.withdrawalIDs = append(fixture.withdrawalIDs, createStoreWithdrawal(t, db, fixture))
	}
	return fixture
}

func seedHealthyEVMCheckpoint(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	allowlistRevision int64,
	now time.Time,
) uuid.UUID {
	t.Helper()
	position, lag := int64(0), int64(0)
	hash := "0x" + strings.Repeat("1", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, Status: models.ChainBlockStatusCanonical,
		Finality:  models.ChainFinalityConfirmed,
		Metadata:  datatypes.JSON([]byte(`{"checkpoint_fixture":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, db, &block)
	checkpoint := models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: "live:evm:canonical:v1",
		NextPosition: position + 1, LastBlockID: &block.ID, LastBlockHash: &hash,
		AllowlistRevision: allowlistRevision, Version: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, db, &checkpoint)
	return checkpoint.ID
}

func createModel(t *testing.T, db *gorm.DB, value any) {
	t.Helper()
	if err := db.Omit(clause.Associations).Create(value).Error; err != nil {
		t.Fatalf("seed %T: %v", value, err)
	}
}

func databaseTime(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var now time.Time
	if err := db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read database time: %v", err)
	}
	return now.UTC()
}

func createStoreWithdrawal(t *testing.T, db *gorm.DB, fixture storeFixture) uuid.UUID {
	t.Helper()
	readyAt := databaseTime(t, db).Add(-time.Minute)
	withdrawal := models.Withdrawal{
		ID:           uuid.New(),
		BlockchainID: fixture.blockchainID, ChainAssetID: fixture.tokenAssetID,
		AllowlistRevision: 1, Source: "treasury",
		Amount: testutil.MustParseExactAmount("1.25"), RawAmount: "1.25",
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: storeDestination,
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &readyAt, RequestedBy: "evm-store-test",
	}
	createModel(t, db, &withdrawal)
	return withdrawal.ID
}

func TestStoreClaimConcurrentSingleOwnerAndImmutableInputs(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	start := make(chan struct{})
	type result struct {
		execution *Execution
		err       error
	}
	results := make(chan result, 2)
	var workers sync.WaitGroup
	for _, owner := range []string{"worker-a", "worker-b"} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			execution, err := fixture.store.claimAllNetworks(t.Context(), owner, 2*time.Minute)
			results <- result{execution: execution, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	var claimed *Execution
	noWork := 0
	for result := range results {
		switch {
		case result.err == nil:
			if claimed != nil {
				t.Fatal("both workers claimed the same withdrawal")
			}
			claimed = result.execution
		case errors.Is(result.err, ErrNoWithdrawal):
			noWork++
		default:
			t.Fatalf("claim error: %v", result.err)
		}
	}
	if claimed == nil || noWork != 1 {
		t.Fatalf("claim results = claimed %t, no-work %d; want one each", claimed != nil, noWork)
	}
	if claimed.Lease.WithdrawalID != fixture.withdrawalIDs[0] || claimed.Lease.FencingToken != 1 ||
		claimed.Lease.AttemptCount != 1 || claimed.Lease.Owner == "" {
		t.Fatalf("unexpected lease: %+v", claimed.Lease)
	}
	if claimed.BlockchainID != fixture.blockchainID ||
		claimed.ChainCode != "evm-8453" || claimed.RuntimeNamespace != "eip155" ||
		claimed.RuntimeReference != "8453" || claimed.ChainAssetID != fixture.tokenAssetID ||
		claimed.NativeChainAssetID != fixture.nativeAssetID {
		t.Fatalf("unexpected execution identity: %+v", claimed)
	}
	if claimed.AssetStandard != models.AssetStandardEVMERC20 || claimed.AssetDecimals != 6 ||
		claimed.AssetContract == nil || *claimed.AssetContract != storeContract ||
		claimed.Amount != "1.25" || claimed.AmountAtomic != "1250000" ||
		claimed.DestinationAddress != storeDestination || claimed.MainAddress != testSignerAddress {
		t.Fatalf("unexpected execution transfer input: %+v", claimed)
	}

	var row struct {
		Status  string
		Attempt int   `gorm:"column:attempt_count"`
		Fence   int64 `gorm:"column:lease_fencing_token"`
	}
	if err := fixture.db.Raw(`
		SELECT status, attempt_count, lease_fencing_token
		  FROM withdrawals WHERE id = ?
	`, fixture.withdrawalIDs[0]).Scan(&row).Error; err != nil {
		t.Fatalf("reload claimed withdrawal: %v", err)
	}
	if row.Status != "signing" || row.Attempt != 1 || row.Fence != 1 {
		t.Fatalf("persisted claim = %+v", row)
	}
}

func TestStoreClaimFailsClosedUntilCanonicalCheckpointFullyRecovers(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	now := databaseTime(t, fixture.db)
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{
			"scanner_stale": true, "scanner_lag": nil,
			"halted_at": now, "halt_reason": "reorg_projection_failed",
			"last_error": "reorg_projection_failed", "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("halt outbound checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	assertNoCheckpointClaim := func(stage string) {
		t.Helper()
		if execution, err := fixture.store.claimAllNetworks(t.Context(), "checkpoint-gated-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) || execution != nil {
			t.Fatalf("%s claim = execution:%#v err:%v, want ErrNoWithdrawal", stage, execution, err)
		}
		var status string
		if err := fixture.db.Raw("SELECT status FROM withdrawals WHERE id = ?", fixture.withdrawalIDs[0]).Scan(&status).Error; err != nil {
			t.Fatal(err)
		}
		if status != "queued" {
			t.Fatalf("%s withdrawal status = %q, want queued", stage, status)
		}
	}
	assertNoCheckpointClaim("halted")

	// Operator removal of only the halt marker cannot reopen money movement.
	result = fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{"halted_at": nil, "halt_reason": nil, "updated_at": now})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("clear only checkpoint halt marker: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	assertNoCheckpointClaim("halt marker cleared but stale")

	result = fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{
			"scanner_stale": false, "scanner_lag": int64(2), "last_error": nil,
			"node_heads_observed_at": now, "last_successful_scan_at": now, "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("publish lagging checkpoint recovery: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	assertNoCheckpointClaim("non-stale but still catching up")

	// This tuple models the terminal step of an approved recovery after the
	// canonical anchor has been independently verified and a scanner success has
	// republished health. Partial/manual recovery remains closed above.
	result = fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{
			"scanner_stale": false, "scanner_lag": int64(0), "last_error": nil,
			"node_heads_observed_at": now, "last_successful_scan_at": now, "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("complete checkpoint recovery: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	execution, err := fixture.store.claimAllNetworks(t.Context(), "checkpoint-gated-worker", time.Minute)
	if err != nil || execution == nil || execution.Lease.WithdrawalID != fixture.withdrawalIDs[0] {
		t.Fatalf("recovered checkpoint claim = execution:%#v err:%v", execution, err)
	}
}

func TestStoreClaimFailsClosedWithoutCanonicalCheckpoint(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	result := fixture.db.Where(
		"blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1",
	).Delete(&models.ChainSyncCheckpoint{})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("remove canonical checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if execution, err := fixture.store.claimAllNetworks(t.Context(), "missing-checkpoint-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) || execution != nil {
		t.Fatalf("missing checkpoint claim = execution:%#v err:%v, want ErrNoWithdrawal", execution, err)
	}
}

func TestStoreClaimSerializesDifferentWithdrawalsOnOneSignerLane(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 2, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	start := make(chan struct{})
	type result struct {
		execution *Execution
		err       error
	}
	results := make(chan result, 2)
	var workers sync.WaitGroup
	for _, owner := range []string{"lane-worker-a", "lane-worker-b"} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			execution, err := fixture.store.claimAllNetworks(t.Context(), owner, 2*time.Minute)
			results <- result{execution: execution, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	claimed, noWork := 0, 0
	for result := range results {
		switch {
		case result.err == nil:
			claimed++
			if result.execution == nil || result.execution.Lease.WithdrawalID == uuid.Nil {
				t.Fatalf("empty successful lane claim: %#v", result.execution)
			}
		case errors.Is(result.err, ErrNoWithdrawal):
			noWork++
		default:
			t.Fatalf("lane claim error: %v", result.err)
		}
	}
	if claimed != 1 || noWork != 1 {
		t.Fatalf("same-lane claims succeeded/no-work = %d/%d, want 1/1", claimed, noWork)
	}

	var rows []struct {
		Status  string `gorm:"column:status"`
		Attempt int    `gorm:"column:attempt_count"`
		Fence   int64  `gorm:"column:lease_fencing_token"`
	}
	if err := fixture.db.Raw(`
		SELECT status, attempt_count, lease_fencing_token
		  FROM withdrawals
		 WHERE id IN ?
		 ORDER BY id
	`, fixture.withdrawalIDs).Scan(&rows).Error; err != nil {
		t.Fatalf("load same-lane withdrawals: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("same-lane withdrawal rows = %d, want 2", len(rows))
	}
	statusCounts := map[string]int{}
	for _, row := range rows {
		statusCounts[row.Status]++
		switch row.Status {
		case "signing":
			if row.Attempt != 1 || row.Fence != 1 {
				t.Fatalf("claimed same-lane row = %+v", row)
			}
		case "queued":
			if row.Attempt != 0 || row.Fence != 0 {
				t.Fatalf("queued same-lane row changed = %+v", row)
			}
		default:
			t.Fatalf("unexpected same-lane status = %+v", row)
		}
	}
	if statusCounts["signing"] != 1 || statusCounts["queued"] != 1 {
		t.Fatalf("same-lane status counts = %#v", statusCounts)
	}
}

func TestStoreClaimUsesDatabaseClock(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	before := databaseTime(t, fixture.db)
	execution, err := fixture.store.claimAllNetworks(t.Context(), "clock-worker", 73*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	after := databaseTime(t, fixture.db)
	if execution.Lease.AcquiredAt.Before(before) || execution.Lease.AcquiredAt.After(after) {
		t.Fatalf("database acquisition time %s outside [%s, %s]", execution.Lease.AcquiredAt, before, after)
	}
	if got := execution.Lease.ExpiresAt.Sub(execution.Lease.AcquiredAt); got != 73*time.Second {
		t.Fatalf("database lease duration = %s, want 73s", got)
	}
	if execution.RuntimeActivatedAt.After(execution.Lease.AcquiredAt) ||
		execution.SignerActivatedAt.After(execution.Lease.AcquiredAt) {
		t.Fatal("claim admitted a future runtime or signer binding")
	}
}

func TestStoreClaimRequiresActiveRuntimeAndSigner(t *testing.T) {
	for _, test := range []struct {
		name            string
		runtimeActivate time.Duration
		signerActivate  time.Duration
	}{
		{name: "future runtime", runtimeActivate: time.Hour, signerActivate: -time.Minute},
		{name: "future signer", runtimeActivate: -time.Minute, signerActivate: time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedStoreFixture(t, fixtureOptions{
				withdrawals: 1, runtimeActivate: test.runtimeActivate, signerActivate: test.signerActivate,
			})
			if _, err := fixture.store.claimAllNetworks(t.Context(), "worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) {
				t.Fatalf("claim error = %v, want ErrNoWithdrawal", err)
			}
			assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[0])
		})
	}
}

func TestStoreClaimRequiresCurrentWithdrawableAssets(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*testing.T, storeFixture)
	}{
		{
			name: "withdrawal asset disabled",
			change: func(t *testing.T, fixture storeFixture) {
				updateAssetState(t, fixture.db, fixture.tokenAssetID, false, 1)
			},
		},
		{
			name: "native fee asset disabled",
			change: func(t *testing.T, fixture storeFixture) {
				updateAssetState(t, fixture.db, fixture.nativeAssetID, false, 1)
			},
		},
		{
			name: "newer activated allowlist revision",
			change: func(t *testing.T, fixture storeFixture) {
				createModel(t, fixture.db, &models.AssetAllowlistRevision{
					BlockchainID: fixture.blockchainID, Revision: 2,
					Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
					ContentHash: "sha256:store-activated-revision-2-" + fixture.blockchainID.String(),
					CreatedBy:   "evm-store-test", ActivatedAt: databaseTime(t, fixture.db),
				})
			},
		},
		{
			name: "pinned allowlist revision is stale",
			change: func(t *testing.T, fixture storeFixture) {
				createModel(t, fixture.db, &models.AssetAllowlistRevision{
					BlockchainID: fixture.blockchainID, Revision: 2,
					Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
					ContentHash: "sha256:store-revision-2-" + fixture.blockchainID.String(),
					CreatedBy:   "evm-store-test", ActivatedAt: databaseTime(t, fixture.db),
				})
				updateAssetState(t, fixture.db, fixture.tokenAssetID, true, 2)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
			test.change(t, fixture)
			if _, err := fixture.store.claimAllNetworks(t.Context(), "worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) {
				t.Fatalf("claim error = %v, want ErrNoWithdrawal", err)
			}
			assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[0])
		})
	}
}

func TestStoreClaimDoesNotReclaimExpiredSigningWork(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	// Two seconds, not the 500ms this used to take. The lease has to outlive the
	// claim's OWN round trip: on 2026-09-22 at load average 15 the claim came
	// back "EVM withdrawal lease lost" from the very statement that took it, and
	// the test read as a broken expiry guard. The schema refuses to backdate
	// lease_expires_at, so real time is the only way to expire one, and the
	// bound is how slow a loaded runner can be -- not how fast this test is.
	execution, err := fixture.store.claimAllNetworks(t.Context(), "expired-worker", 2*time.Second)
	if err != nil {
		t.Fatalf("initial claim: %v", err)
	}
	if err := fixture.db.Exec("SELECT pg_sleep(2.1)").Error; err != nil {
		t.Fatalf("advance beyond database lease: %v", err)
	}
	if _, err := fixture.store.claimAllNetworks(t.Context(), "replacement-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("replacement claim error = %v, want ErrNoWithdrawal", err)
	}
	if err := fixture.store.RetryPreBroadcast(t.Context(), execution.Lease, 0, "retryable"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired retry error = %v, want ErrLeaseLost", err)
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), execution.Lease, "expired", "Lease expired"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired failure error = %v, want ErrLeaseLost", err)
	}
	var status string
	if err := fixture.db.Raw("SELECT status FROM withdrawals WHERE id = ?", fixture.withdrawalIDs[0]).Scan(&status).Error; err != nil {
		t.Fatalf("reload expired withdrawal: %v", err)
	}
	if status != "signing" {
		t.Fatalf("expired withdrawal status = %q, want signing for reconciliation", status)
	}
}

func TestStoreRenewRejectsStaleFence(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	execution, err := fixture.store.claimAllNetworks(t.Context(), "renew-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	renewed, err := fixture.store.Renew(t.Context(), execution.Lease, 2*time.Minute)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if !renewed.ExpiresAt.After(execution.Lease.ExpiresAt) || renewed.FencingToken != execution.Lease.FencingToken {
		t.Fatalf("renewed lease = %+v, original = %+v", renewed, execution.Lease)
	}
	stale := renewed
	stale.FencingToken++
	if _, err := fixture.store.Renew(t.Context(), stale, 3*time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale renewal error = %v, want ErrLeaseLost", err)
	}
}

func TestStorePreBroadcastRetryAndFailureAreFenced(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	first, err := fixture.store.claimAllNetworks(t.Context(), "first-worker", time.Minute)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := fixture.store.RetryPreBroadcast(t.Context(), first.Lease, 0, "temporary_signer_error"); err != nil {
		t.Fatalf("safe retry: %v", err)
	}
	second, err := fixture.store.claimAllNetworks(t.Context(), "second-worker", time.Minute)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second.Lease.FencingToken != first.Lease.FencingToken+1 || second.Lease.AttemptCount != 2 {
		t.Fatalf("second lease = %+v, first = %+v", second.Lease, first.Lease)
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), first.Lease, "stale", "Stale worker"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale failure error = %v, want ErrLeaseLost", err)
	}
	if err := fixture.store.RetryPreBroadcast(t.Context(), second.Lease, 0, "provider secret"); err == nil {
		t.Fatal("retry accepted an unsafe failure code")
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), second.Lease, "invalid_request", strings.Repeat("x", 501)); err == nil {
		t.Fatal("failure accepted an oversized public message")
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), second.Lease, "invalid_request", "  Withdrawal cannot be signed  "); err != nil {
		t.Fatalf("safe failure: %v", err)
	}
	var row struct {
		Status         string
		FailureCode    *string    `gorm:"column:failure_code"`
		FailureMessage *string    `gorm:"column:failure_message"`
		CompletedAt    *time.Time `gorm:"column:completed_at"`
	}
	if err := fixture.db.Raw(`
		SELECT status, failure_code, failure_message, completed_at
		  FROM withdrawals WHERE id = ?
	`, second.Lease.WithdrawalID).Scan(&row).Error; err != nil {
		t.Fatalf("reload failed withdrawal: %v", err)
	}
	if row.Status != "failed" || row.FailureCode == nil || *row.FailureCode != "invalid_request" ||
		row.FailureMessage == nil || *row.FailureMessage != "Withdrawal cannot be signed" || row.CompletedAt == nil {
		t.Fatalf("failed withdrawal = %+v", row)
	}
}

func TestStorePreBroadcastTransitionRejectsSignedEvidence(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	execution, err := fixture.store.claimAllNetworks(t.Context(), "signer-worker", 2*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	allocationID := addNonceAllocation(t, fixture, execution.Lease)
	addSignedIntent(t, fixture, execution.Lease, allocationID)

	if err := fixture.store.RetryPreBroadcast(t.Context(), execution.Lease, time.Second, "signer_unavailable"); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("retry with signed evidence error = %v, want ErrReconciliationRequired", err)
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), execution.Lease, "signing_failed", "Signing failed safely"); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("fail with signed evidence error = %v, want ErrReconciliationRequired", err)
	}
	var status string
	if err := fixture.db.Raw("SELECT status FROM withdrawals WHERE id = ?", execution.Lease.WithdrawalID).Scan(&status).Error; err != nil {
		t.Fatalf("reload withdrawal: %v", err)
	}
	if status != "signing" {
		t.Fatalf("withdrawal status = %q, want signing", status)
	}
}

func TestStoreClaimSkipsSignerLaneWithNonterminalNonce(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 2, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	first, err := fixture.store.claimAllNetworks(t.Context(), "first-worker", 2*time.Minute)
	if err != nil {
		t.Fatalf("claim first withdrawal: %v", err)
	}
	addNonceAllocation(t, fixture, first.Lease)

	if _, err := fixture.store.claimAllNetworks(t.Context(), "second-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("second claim error = %v, want ErrNoWithdrawal", err)
	}
	assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[1])
}

func addNonceAllocation(t *testing.T, fixture storeFixture, lease Lease) uuid.UUID {
	t.Helper()
	now := databaseTime(t, fixture.db)
	state := EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, Address: testSignerAddress,
		NextNonce:            testutil.MustParseExactAmount("0"),
		ObservedPendingNonce: testutil.MustParseExactAmount("0"), ObservedAt: now,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	createModel(t, fixture.db, &state)
	allocation := EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: state.ID, BlockchainID: fixture.blockchainID,
		Address: testSignerAddress, WithdrawalID: lease.WithdrawalID, Generation: 1,
		Nonce: testutil.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: lease.FencingToken, AllocatedBy: lease.Owner,
		Status:   EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	createModel(t, fixture.db, &allocation)
	return allocation.ID
}

func updateAssetState(t *testing.T, db *gorm.DB, assetID uuid.UUID, withdrawEnabled bool, revision int64) {
	t.Helper()
	result := db.Exec(`
		UPDATE chain_asset_states
		   SET withdraw_enabled = ?, allowlist_revision = ?, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?
	`, withdrawEnabled, revision, assetID)
	if result.Error != nil {
		t.Fatalf("update asset state: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("update asset state affected %d rows", result.RowsAffected)
	}
}

func addSignedIntent(t *testing.T, fixture storeFixture, lease Lease, allocationID uuid.UUID) {
	t.Helper()
	wire := []byte{0x01, 0x02, 0x03}
	digest := sha256.Sum256(wire)
	intent := SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: lease.WithdrawalID,
		BlockchainID: fixture.blockchainID, ChainAssetID: fixture.tokenAssetID,
		SigningGeneration: 1, WithdrawalFencingToken: lease.FencingToken,
		Protocol:               OutboundProtocolEVM,
		ProtocolIdentity:       datatypes.JSON([]byte(`{"nonce":"0","from_address":"` + testSignerAddress + `"}`)),
		EVMNonceAllocationID:   &allocationID,
		TxHash:                 "0x" + fmt.Sprintf("%064x", 1),
		SignedTransactionBytes: wire, SignedTransactionSHA256: digest[:],
		Serializer: "evm-test", SignerKeyReference: "test-key", SignerKeyVersion: "1",
		SignedBy: lease.Owner, SignedAt: databaseTime(t, fixture.db),
	}
	createModel(t, fixture.db, &intent)
}

func assertQueuedUnclaimed(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	var row struct {
		Status  string
		Attempt int   `gorm:"column:attempt_count"`
		Fence   int64 `gorm:"column:lease_fencing_token"`
	}
	if err := db.Raw(`
		SELECT status, attempt_count, lease_fencing_token
		  FROM withdrawals WHERE id = ?
	`, withdrawalID).Scan(&row).Error; err != nil {
		t.Fatalf("reload queued withdrawal: %v", err)
	}
	if row.Status != "queued" || row.Attempt != 0 || row.Fence != 0 {
		t.Fatalf("queued withdrawal changed: %+v", row)
	}
}
