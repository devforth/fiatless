package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	testSweepLaneDestination = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testSweepHoldAtomic      = "1000000000000000000"
)

type testNativeSweepReservation struct {
	itemID        uuid.UUID
	planID        uuid.UUID
	reservationID uuid.UUID
	projectID     uuid.UUID
	blockchainID  uuid.UUID
	nativeAssetID uuid.UUID
	accountID     uuid.UUID
}

func seedNativeSweepReservationPlan(
	t *testing.T,
	db *gorm.DB,
	projectID, blockchainID, nativeAssetID, accountID uuid.UUID,
	sourceAddress string,
) testNativeSweepReservation {
	t.Helper()
	now := databaseTime(t, db).Truncate(time.Microsecond)
	var anchor struct {
		CheckpointID      uuid.UUID `gorm:"column:checkpoint_id"`
		CheckpointVersion int64     `gorm:"column:checkpoint_version"`
		BlockID           uuid.UUID `gorm:"column:block_id"`
		BlockPosition     int64     `gorm:"column:block_position"`
		BlockHash         string    `gorm:"column:block_hash"`
	}
	if err := db.Raw(`
		SELECT checkpoint.id AS checkpoint_id,
		       checkpoint.version AS checkpoint_version,
		       block.id AS block_id,
		       block.position AS block_position,
		       block.block_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = 'live:evm:canonical:v1'
	`, blockchainID).Scan(&anchor).Error; err != nil {
		t.Fatalf("load native sweep anchor: %v", err)
	}
	if anchor.CheckpointID == uuid.Nil || anchor.BlockID == uuid.Nil || anchor.BlockHash == "" {
		t.Fatalf("incomplete native sweep anchor: %#v", anchor)
	}

	requiredConfirmations := int64(1)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: blockchainID, Version: 1,
		Mode:                      models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &requiredConfirmations,
		CreatedBy:                 "sweep-lane-integration", ChangeReason: "test fixture",
		ActivatedAt: now.Add(-time.Minute), CreatedAt: now.Add(-time.Minute),
	}
	createModel(t, db, &policy)

	nextAttemptAt := now.Add(-time.Minute)
	wallet := models.DepositWallet{
		ID: uuid.New(), ProjectID: projectID, BlockchainID: blockchainID,
		ExternalID: "sweep-lane-" + uuid.NewString(), RequestedAddressType: "evm_hex",
		Status:            models.DepositWalletStatusQueued,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       10, NextAttemptAt: &nextAttemptAt,
		RequestedBy: "sweep-lane-integration",
		CreatedAt:   now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
	}
	createModel(t, db, &wallet)

	session := models.EVMSweepSession{
		ID: uuid.New(), ProjectID: projectID, BlockchainID: blockchainID,
		ChainAssetID: nativeAssetID, RequestToken: uuid.New(), AllowlistRevision: 1,
		SweepPolicyDigest: "sweep-lane-integration-v1",
		TreasuryAddress:   testSweepLaneDestination,
		PlanningCutoffAt:  now.Add(-time.Minute), Status: models.EVMSweepSessionStatusPlanned,
		MaxAttempts: 20, CreatedBy: "sweep-lane-integration",
		Metadata:  datatypes.JSON([]byte(`{"test":true}`)),
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
	}
	createModel(t, db, &session)

	item := models.EVMSweepItem{
		ID: uuid.New(), SessionID: session.ID, ProjectID: projectID,
		BlockchainID: blockchainID, ChainAssetID: nativeAssetID,
		DepositWalletID: wallet.ID, SourceAddress: sourceAddress,
		DerivationPath: "m/44'/60'/0'/0/7", Status: models.EVMSweepItemStatusQueued,
		Metadata:  datatypes.JSON([]byte(`{"test":true}`)),
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
	}
	createModel(t, db, &item)

	observation := models.EVMSweepBalanceObservation{
		ID: uuid.New(), EVMSweepItemID: item.ID, BlockchainID: blockchainID,
		CheckpointID: anchor.CheckpointID, CheckpointVersion: anchor.CheckpointVersion,
		ConfirmationPolicyID: policy.ID, ConfirmationPolicyVersion: policy.Version,
		BlockID: anchor.BlockID, BlockPosition: anchor.BlockPosition, BlockHash: anchor.BlockHash,
		SourceAddress: sourceAddress, EIP155ChainID: eip155Fence(8453), Provider: "sweep-integration",
		ConfirmedEffectsBalanceAtomic: testutil.MustParseExactAmount("1000000000000000001"),
		NodeBalanceAtomic:             testutil.MustParseExactAmount("1000000000000000001"),
		ObservedAt:                    now,
	}
	createModel(t, db, &observation)

	feeDigest := "sha256:" + strings.Repeat("1", 64)
	plan := models.EVMSweepNativePlan{
		ID: uuid.New(), EVMSweepItemID: item.ID, BalanceObservationID: observation.ID,
		BlockchainID: blockchainID, ChainAssetID: nativeAssetID,
		Outcome:       models.EVMSweepNativePlanOutcomeTransfer,
		SourceAddress: sourceAddress, DestinationAddress: testSweepLaneDestination,
		EIP155ChainID: eip155Fence(8453), SweepPolicyDigest: session.SweepPolicyDigest,
		BalanceCeilingAtomic:     testutil.MustParseExactAmount("1000000000000000001"),
		MinimumSweepAmountAtomic: testutil.MustParseExactAmount("1"),
		RetainAmountAtomic:       testutil.MustParseExactAmount("0"),
		FeePolicy:                "normal", FeeMode: models.EVMSweepFeeModeLegacy,
		FeePolicyDigest: feeDigest, FeeProvider: "sweep-integration",
		FeeObservedBlockPosition: anchor.BlockPosition, FeeObservedBlockHash: anchor.BlockHash,
		FeeObservedBaseFeeAtomic: testutil.MustParseExactAmount("0"),
		GasLimit:                 1, LegacyGasPriceAtomic: testutil.MustParseExactAmount(testSweepHoldAtomic),
		MaxPriorityFeeAtomic: testutil.MustParseExactAmount("0"),
		MaxFeePerGasAtomic:   testutil.MustParseExactAmount("0"),
		MaximumFeeAtomic:     testutil.MustParseExactAmount(testSweepHoldAtomic),
		AmountAtomic:         testutil.MustParseExactAmount("1"), PlanGeneration: 1,
		FeeQuoteStartedAt: &now, PlannedAt: now,
	}
	createModel(t, db, &plan)

	return testNativeSweepReservation{
		itemID: item.ID, planID: plan.ID, reservationID: uuid.New(),
		projectID: projectID, blockchainID: blockchainID,
		nativeAssetID: nativeAssetID, accountID: accountID,
	}
}

func insertNativeSweepReservation(t *testing.T, db *gorm.DB, seed testNativeSweepReservation) {
	t.Helper()
	err := db.Transaction(func(tx *gorm.DB) error {
		result := tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'reserved', updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'
		`, seed.itemID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("native sweep item was not queued")
		}
		result = tx.Exec(`
			INSERT INTO evm_sweep_fee_reservations (
				id, evm_sweep_item_id, project_id, blockchain_id,
				native_chain_asset_id, project_asset_account_id,
				native_plan_id, erc20_plan_id, plan_generation,
				amount, raw_amount, reservation_token, reserved_by, status
			) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, 1, 1::numeric, '1', ?, ?, 'active')
		`, seed.reservationID, seed.itemID, seed.projectID, seed.blockchainID,
			seed.nativeAssetID, seed.accountID, seed.planID, uuid.New(), "sweep-lane-integration")
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("native sweep reservation was not inserted")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert native sweep reservation: %v", err)
	}
}

func seedNativeSweepReservation(
	t *testing.T,
	db *gorm.DB,
	projectID, blockchainID, nativeAssetID, accountID uuid.UUID,
	sourceAddress string,
) testNativeSweepReservation {
	t.Helper()
	seed := seedNativeSweepReservationPlan(
		t, db, projectID, blockchainID, nativeAssetID, accountID, sourceAddress,
	)
	insertNativeSweepReservation(t, db, seed)
	return seed
}

func newSweepHoldAccount(
	t *testing.T,
	db *gorm.DB,
	projectID, blockchainID, nativeAssetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	account := models.ProjectAssetAccount{
		ID: uuid.New(), ProjectID: projectID, BlockchainID: blockchainID,
		ChainAssetID: nativeAssetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	createModel(t, db, &account)
	postSweepHoldAdjustment(
		t, db, account.ID, projectID, blockchainID, nativeAssetID,
		models.ProjectAssetPostingDirectionCredit, "1",
	)
	return account.ID
}

func postSweepHoldAdjustment(
	t *testing.T,
	db *gorm.DB,
	accountID, projectID, blockchainID, assetID uuid.UUID,
	direction models.ProjectAssetPostingDirection,
	amount string,
) {
	t.Helper()
	now := databaseTime(t, db)
	project := projectID
	audit := models.AuditEvent{
		ID: uuid.New(), ProjectID: &project,
		ActorType: models.AuditActorTypeAdminUser, ActorID: "operator@example.test",
		Action: "evm.sweep.integration.adjustment", TargetType: "project_asset_account",
		TargetID: accountID.String(), Metadata: datatypes.JSON([]byte(`{"test":true}`)),
		OccurredAt: now,
	}
	createModel(t, db, &audit)
	exact := testutil.MustParseExactAmount(amount)
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: accountID,
		ProjectID: projectID, BlockchainID: blockchainID, ChainAssetID: assetID,
		Direction: direction, Amount: exact, RawAmount: exact.String(),
		Role:         models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &audit.ID, CreatedBy: "operator@example.test", EffectiveAt: now,
	}
	createModel(t, db, &posting)
}

func waitForDatabaseLockWait(t *testing.T, db *gorm.DB, queryFragment string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_stat_activity
				 WHERE datname = current_database()
				   AND pid <> pg_backend_pid()
				   AND state = 'active'
				   AND wait_event_type = 'Lock'
				   AND query LIKE ?
			)
		`, "%"+queryFragment+"%").Scan(&waiting).Error; err != nil {
			t.Fatalf("inspect database lock waiter: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("database query containing %q did not wait on a lock", queryFragment)
}

func TestStoreClaimsRefuseActiveSweepSignerLane(t *testing.T) {
	for _, test := range []struct {
		name  string
		claim func(storeFixture) (*Execution, error)
	}{
		{
			name: "all networks",
			claim: func(fixture storeFixture) (*Execution, error) {
				return fixture.store.claimAllNetworks(t.Context(), "sweep-lane-worker", time.Minute)
			},
		},
		{
			name: "network allowlist",
			claim: func(fixture storeFixture) (*Execution, error) {
				return fixture.store.ClaimForNetworks(
					t.Context(), "sweep-lane-worker", time.Minute,
					[]uuid.UUID{fixture.blockchainID},
				)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedStoreFixture(t, fixtureOptions{
				withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
			})
			accountID := newSweepHoldAccount(
				t, fixture.db, testProjectID, fixture.blockchainID, fixture.nativeAssetID,
			)
			seed := seedNativeSweepReservation(
				t, fixture.db, testProjectID, fixture.blockchainID,
				fixture.nativeAssetID, accountID, testSignerAddress,
			)
			var laneCount int64
			if err := fixture.db.Table("active_evm_address_lanes").
				Where("blockchain_id = ? AND address = ? AND owner_kind = 'sweep' AND owner_id = ?",
					fixture.blockchainID, testSignerAddress, seed.itemID).
				Count(&laneCount).Error; err != nil {
				t.Fatalf("load active sweep lane: %v", err)
			}
			if laneCount != 1 {
				t.Fatalf("active sweep lanes = %d, want 1", laneCount)
			}

			execution, err := test.claim(fixture)
			if !errors.Is(err, ErrNoWithdrawal) || execution != nil {
				t.Fatalf("claim over active sweep lane = execution:%#v err:%v", execution, err)
			}
			assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[0])
		})
	}
}

func TestStoreClaimRechecksSweepLaneAfterSharedAdvisoryLock(t *testing.T) {
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	accountID := newSweepHoldAccount(
		t, fixture.db, testProjectID, fixture.blockchainID, fixture.nativeAssetID,
	)
	seed := seedNativeSweepReservationPlan(
		t, fixture.db, testProjectID, fixture.blockchainID,
		fixture.nativeAssetID, accountID, testSignerAddress,
	)
	laneKey := "evm-outbound-lane:" + fixture.blockchainID.String() + ":" + testSignerAddress
	holder := fixture.db.Begin()
	if holder.Error != nil {
		t.Fatal(holder.Error)
	}
	t.Cleanup(func() { _ = holder.Rollback().Error })
	if err := holder.Exec(
		"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", laneKey,
	).Error; err != nil {
		t.Fatalf("hold shared EVM address lane: %v", err)
	}

	type claimResult struct {
		execution *Execution
		err       error
	}
	claimDone := make(chan claimResult, 1)
	go func() {
		execution, err := fixture.store.claimAllNetworks(
			context.Background(), "sweep-lane-race-worker", time.Minute,
		)
		claimDone <- claimResult{execution: execution, err: err}
	}()
	waitForDatabaseLockWait(t, fixture.db, "pg_advisory_xact_lock")
	insertNativeSweepReservation(t, holder, seed)
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("publish sweep lane before withdrawal recheck: %v", err)
	}

	select {
	case result := <-claimDone:
		if !errors.Is(result.err, ErrNoWithdrawal) || result.execution != nil {
			t.Fatalf("post-lock sweep-lane claim = execution:%#v err:%v", result.execution, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("withdrawal claim did not finish after the sweep lane committed")
	}
	assertQueuedUnclaimed(t, fixture.db, fixture.withdrawalIDs[0])
	var activeReservations int64
	if err := fixture.db.Table("evm_sweep_fee_reservations").
		Where("id = ? AND status = 'active'", seed.reservationID).
		Count(&activeReservations).Error; err != nil {
		t.Fatal(err)
	}
	if activeReservations != 1 {
		t.Fatalf("winning active sweep reservation count = %d, want 1", activeReservations)
	}
}

func TestPrepareSignedAttemptRejectsForeignSweepLaneWithoutSigning(t *testing.T) {
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	nativeAccountID := fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	seed := seedNativeSweepReservationPlan(
		t, fixture.db, testProjectID, fixture.blockchainID,
		fixture.nativeAssetID, nativeAccountID, fixture.signerAddress,
	)
	// The approved reservation path cannot take a lane already owned by a
	// signing withdrawal. Bypass only that migration trigger in this isolated
	// database to model retained/corrupt foreign ownership; preparation must
	// still fail closed before a key is used.
	if err := fixture.db.Exec(
		"ALTER TABLE evm_sweep_fee_reservations DISABLE TRIGGER USER",
	).Error; err != nil {
		t.Fatalf("disable sweep-lane insertion guard: %v", err)
	}
	insertNativeSweepReservation(t, fixture.db, seed)
	if err := fixture.db.Exec(
		"ALTER TABLE evm_sweep_fee_reservations ENABLE TRIGGER USER",
	).Error; err != nil {
		t.Fatalf("restore sweep-lane insertion guard: %v", err)
	}

	validSigner := testWallet(t, strings.Repeat("1", 64))
	signerCalled := false
	signer := signerStub{
		address: validSigner.GetAddress(),
		sign: func(transaction *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
			signerCalled = true
			return validSigner.SignTransaction(transaction, chainID)
		},
	}
	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, signer,
		SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
			ProviderID: preparationProviderID,
		},
	)
	if !errors.Is(err, ErrLeaseLost) || signerCalled {
		t.Fatalf("foreign sweep lane preparation = signer-called:%t err:%v", signerCalled, err)
	}
	assertNoPreparationEvidence(t, fixture, withdrawalID)
}

func TestPrepareSignedAttemptOwnLaneKeepsCheckpointLockAheadOfAccounts(t *testing.T) {
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	nativeAccountID := fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	var ownLaneCount int64
	if err := fixture.db.Table("active_evm_address_lanes").
		Where("blockchain_id = ? AND address = ? AND owner_kind = 'withdrawal' AND owner_id = ?",
			fixture.blockchainID, fixture.signerAddress, withdrawalID).
		Count(&ownLaneCount).Error; err != nil {
		t.Fatal(err)
	}
	if ownLaneCount != 1 {
		t.Fatalf("own withdrawal lane count = %d, want 1", ownLaneCount)
	}

	accountHolder := fixture.db.Begin()
	if accountHolder.Error != nil {
		t.Fatal(accountHolder.Error)
	}
	t.Cleanup(func() { _ = accountHolder.Rollback().Error })
	var lockedAccount struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := accountHolder.Raw(
		"SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE", nativeAccountID,
	).Scan(&lockedAccount).Error; err != nil || lockedAccount.ID != nativeAccountID {
		t.Fatalf("hold native account lock: id=%s err=%v", lockedAccount.ID, err)
	}

	type preparationResult struct {
		attempt PreparedSignedAttempt
		err     error
	}
	prepareDone := make(chan preparationResult, 1)
	signer := testWallet(t, strings.Repeat("1", 64))
	go func() {
		attempt, err := fixture.store.PrepareSignedAttempt(
			context.Background(), execution.Lease,
			signer,
			SignedAttemptEstimate{
				ObservedPendingNonce: 0, GasLimit: 65_000,
				MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
				ProviderID: preparationProviderID,
			},
		)
		prepareDone <- preparationResult{attempt: attempt, err: err}
	}()
	waitForDatabaseLockWait(t, fixture.db, "project_asset_accounts")

	checkpointUpdateDone := make(chan error, 1)
	go func() {
		checkpointUpdateDone <- fixture.db.Exec(`
			/* sweep-lane-checkpoint-lock-order */
			UPDATE chain_sync_checkpoints
			   SET updated_at = clock_timestamp()
			 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
		`, fixture.blockchainID).Error
	}()
	waitForDatabaseLockWait(t, fixture.db, "sweep-lane-checkpoint-lock-order")
	if err := accountHolder.Rollback().Error; err != nil {
		t.Fatalf("release native account lock: %v", err)
	}

	var result preparationResult
	select {
	case result = <-prepareDone:
	case <-time.After(5 * time.Second):
		t.Fatal("own-lane preparation did not finish after the account lock was released")
	}
	if result.err != nil || result.attempt.BroadcastAttemptID == uuid.Nil {
		t.Fatalf("own-lane preparation = attempt:%#v err:%v", result.attempt, result.err)
	}
	select {
	case err := <-checkpointUpdateDone:
		if err != nil {
			t.Fatalf("checkpoint update after preparation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("checkpoint update did not finish after preparation released its shared lock")
	}
}

func TestCanonicalSendAuthorizationDeniesCombinedSweepAndWithdrawalHolds(t *testing.T) {
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	var nativeAccount struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`
		SELECT id
		  FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, testProjectID, fixture.blockchainID, fixture.nativeAssetID).Scan(&nativeAccount).Error; err != nil {
		t.Fatalf("load canonical send native account: %v", err)
	}
	nativeAccountID := nativeAccount.ID
	postSweepHoldAdjustment(
		t, fixture.db, nativeAccountID, testProjectID, fixture.blockchainID,
		fixture.nativeAssetID, models.ProjectAssetPostingDirectionCredit, "1",
	)
	seedNativeSweepReservation(
		t, fixture.db, testProjectID, fixture.blockchainID,
		fixture.nativeAssetID, nativeAccountID,
		"0xcccccccccccccccccccccccccccccccccccccccc",
	)
	postSweepHoldAdjustment(
		t, fixture.db, nativeAccountID, testProjectID, fixture.blockchainID,
		fixture.nativeAssetID, models.ProjectAssetPostingDirectionDebit, "1",
	)
	var solvency struct {
		PostedBalance   string `gorm:"column:posted_balance"`
		WithdrawalHolds string `gorm:"column:withdrawal_holds"`
		SweepHolds      string `gorm:"column:sweep_holds"`
		CombinedHolds   string `gorm:"column:combined_holds"`
	}
	if err := fixture.db.Raw(`
		SELECT COALESCE((
		           SELECT SUM(CASE WHEN posting.direction = 'credit'
		                           THEN posting.amount ELSE -posting.amount END)
		             FROM project_asset_postings AS posting
		            WHERE posting.project_asset_account_id = ?
		       ), 0)::text AS posted_balance,
		       COALESCE(SUM(hold.amount) FILTER (
		           WHERE hold.hold_kind <> 'evm_sweep_fee'
		       ), 0)::text AS withdrawal_holds,
		       COALESCE(SUM(hold.amount) FILTER (
		           WHERE hold.hold_kind = 'evm_sweep_fee'
		       ), 0)::text AS sweep_holds,
		       COALESCE(SUM(hold.amount), 0)::text AS combined_holds
		  FROM active_project_asset_holds AS hold
		 WHERE hold.project_asset_account_id = ?
	`, nativeAccountID, nativeAccountID).Scan(&solvency).Error; err != nil {
		t.Fatalf("load combined hold setup: %v", err)
	}
	if solvency.PostedBalance != "1" ||
		solvency.WithdrawalHolds != "0.00000000000013" ||
		solvency.SweepHolds != "1" ||
		solvency.CombinedHolds != "1.00000000000013" {
		t.Fatalf("combined hold setup = %#v", solvency)
	}

	invoked := false
	err := fixture.store.WithCanonicalSendAuthorization(
		t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
		func(context.Context) error {
			invoked = true
			return nil
		},
	)
	if !errors.Is(err, ErrCanonicalSendAdmissionDenied) || invoked {
		t.Fatalf("combined sweep/withdrawal holds = callback:%t err:%v", invoked, err)
	}
}

func eip155Fence(chainID int64) *int64 { return &chainID }
