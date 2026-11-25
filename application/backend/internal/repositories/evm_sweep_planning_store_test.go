package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestEVMSweepPlanningStoreClaimsOnceAndFencesReclaim(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	session := newQueuedSweepSession(t, db, fixture)
	newSweepDepositWallet(t, db, fixture)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if err != nil {
		t.Fatal(err)
	}

	type claimResult struct {
		lease *evmsweep.PlanningLease
		err   error
	}
	start := make(chan struct{})
	results := make(chan claimResult, 2)
	for _, owner := range []string{"planner-a", "planner-b"} {
		owner := owner
		go func() {
			<-start
			lease, claimErr := store.ClaimPlanningForNetworks(
				context.Background(), owner, 100*time.Millisecond, []uuid.UUID{fixture.BlockchainID},
			)
			results <- claimResult{lease: lease, err: claimErr}
		}()
	}
	close(start)
	first, second := <-results, <-results
	var winner *evmsweep.PlanningLease
	for _, result := range []claimResult{first, second} {
		switch {
		case result.err == nil:
			if winner != nil {
				t.Fatal("two planners claimed the same sweep session")
			}
			winner = result.lease
		case errors.Is(result.err, evmsweep.ErrNoPlanningSession):
		default:
			t.Fatalf("concurrent planning claim: %v", result.err)
		}
	}
	if winner == nil || winner.FencingToken != 1 || winner.AttemptCount != 1 {
		t.Fatalf("first planning lease = %+v", winner)
	}
	if result := db.Model(&models.EVMSweepSession{}).Where("id = ?", winner.SessionID).
		Update("lease_expires_at", gorm.Expr("lease_acquired_at + INTERVAL '1 microsecond'")); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("expire planning lease: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	reclaimed, err := store.ClaimPlanningForNetworks(
		context.Background(), "planner-recovery", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatalf("reclaim expired planning lease: %v", err)
	}
	if reclaimed.SessionID != winner.SessionID || reclaimed.FencingToken != 2 ||
		reclaimed.AttemptCount != 2 || reclaimed.Owner != "planner-recovery" {
		t.Fatalf("reclaimed planning lease = %+v, prior=%+v", reclaimed, winner)
	}
	if _, err := store.AdvancePlanningPage(context.Background(), *winner, 10); !errors.Is(err, evmsweep.ErrLeaseLost) {
		t.Fatalf("stale planning page error = %v, want lease lost", err)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 0)
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.PlanningCursor != nil || persisted.LeaseFencingToken != reclaimed.FencingToken ||
		persisted.LeaseOwner == nil || *persisted.LeaseOwner != reclaimed.Owner {
		t.Fatalf("stale page changed reclaimed planning state: %+v", persisted)
	}
}

func TestEVMSweepPlanningStoreTransitionsCompletedPlanningToPlanned(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	first, err := store.ClaimPlanningForNetworks(
		context.Background(), "handoff-planner-a", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.AdvancePlanningPage(context.Background(), *first, 10)
	if err != nil || !page.Completed {
		t.Fatalf("complete planning: page=%+v err=%v", page, err)
	}
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusPlanned || persisted.FailureCode != nil ||
		persisted.LeaseOwner != nil || persisted.LeaseAcquiredAt != nil || persisted.LeaseExpiresAt != nil {
		t.Fatalf("completed planning session = %+v", persisted)
	}
	if _, err := store.ClaimPlanningForNetworks(
		context.Background(), "handoff-planner-b", time.Minute, []uuid.UUID{fixture.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPlanningSession) {
		t.Fatalf("planned session reclaim error = %v, want no planning session", err)
	}
	if _, err := store.AdvancePlanningPage(context.Background(), *first, 10); !errors.Is(err, evmsweep.ErrLeaseLost) {
		t.Fatalf("planned session page replay error = %v, want lease lost", err)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 1)
}

func TestEVMSweepPlanningStorePagesAtomicallyWithoutExecution(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	for range 3 {
		newSweepDepositWallet(t, db, fixture)
	}
	session := newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "page-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}

	first, err := store.AdvancePlanningPage(context.Background(), *lease, 2)
	if err != nil {
		t.Fatalf("advance first planning page: %v", err)
	}
	if first.Scanned != 2 || first.Enrolled != 2 || first.Skipped != 0 || first.Completed || first.Cursor == nil {
		t.Fatalf("first planning page = %+v", first)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 2)

	second, err := store.AdvancePlanningPage(context.Background(), *lease, 2)
	if err != nil {
		t.Fatalf("advance final planning page: %v", err)
	}
	if second.Scanned != 1 || second.Enrolled != 1 || second.Skipped != 0 || !second.Completed || second.Cursor == nil {
		t.Fatalf("final planning page = %+v", second)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 3)

	if _, err := store.AdvancePlanningPage(context.Background(), *lease, 2); !errors.Is(err, evmsweep.ErrLeaseLost) {
		t.Fatalf("completed planning replay error = %v, want lease lost", err)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 3)
	var databaseTimed int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM evm_sweep_items
		 WHERE session_id = ? AND created_at = updated_at AND created_at <= clock_timestamp()
	`, session.ID).Scan(&databaseTimed).Error; err != nil {
		t.Fatal(err)
	}
	if databaseTimed != 3 {
		t.Fatalf("database-timed planning items = %d, want 3", databaseTimed)
	}

	var mismatched int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM evm_sweep_items AS item
		  JOIN deposit_wallets AS deposit ON deposit.id = item.deposit_wallet_id
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		 WHERE item.session_id = ?
		   AND (item.source_address <> lower(deposit.address) OR
		        item.derivation_path <> wallet.derivation_path)
	`, session.ID).Scan(&mismatched).Error; err != nil {
		t.Fatal(err)
	}
	if mismatched != 0 {
		t.Fatalf("planning persisted %d invented wallet identities", mismatched)
	}
}

func TestEVMSweepPlanningStoreFreezesCutoffAndEligibility(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	valid := newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	cutoff := session.PlanningCutoffAt.UTC()

	newPlannerDepositWallet(t, db, fixture,
		cutoff.Add(time.Second), cutoff.Add(2*time.Second), durablePtr(cutoff.Add(3*time.Second)),
		fixture.NativeAssetID)
	newPlannerDepositWallet(t, db, fixture,
		cutoff.Add(-time.Minute), cutoff.Add(time.Second), durablePtr(cutoff.Add(2*time.Second)),
		fixture.NativeAssetID)
	newPlannerDepositWallet(t, db, fixture,
		cutoff.Add(-time.Minute), cutoff.Add(-30*time.Second), nil, fixture.NativeAssetID)
	newPlannerDepositWallet(t, db, fixture,
		cutoff.Add(-time.Minute), cutoff.Add(-30*time.Second), durablePtr(cutoff.Add(-20*time.Second)),
		fixture.TokenAssetID)
	lateAssetEnrollment := newPlannerDepositWallet(t, db, fixture,
		cutoff.Add(-time.Minute), cutoff.Add(-30*time.Second), durablePtr(cutoff.Add(-20*time.Second)))
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: lateAssetEnrollment.ID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, AllowlistRevision: 1, CreatedAt: cutoff.Add(time.Second),
	}).Error; err != nil {
		t.Fatalf("create post-cutoff asset enrollment: %v", err)
	}
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "eligibility-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.AdvancePlanningPage(context.Background(), *lease, 100)
	if err != nil {
		t.Fatalf("advance eligibility page: %v", err)
	}
	if !page.Completed || page.Scanned != 1 || page.Enrolled != 1 || page.Skipped != 0 {
		t.Fatalf("eligibility planning page = %+v", page)
	}
	var item models.EVMSweepItem
	if err := db.First(&item, "session_id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.DepositWalletID != valid.ID || item.SourceAddress != *valid.Address {
		t.Fatalf("eligible planning item = %+v, want wallet %s", item, valid.ID)
	}
}

func TestEVMSweepPlanningStoreKeepsEarlierAssetRequestAcrossRevision(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	ensureSweepFixtureEnabled(t, db, fixture)
	addSweepAllowlistRevision(t, db, fixture.BlockchainID, 2, time.Now().UTC().Add(-time.Second))
	if result := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ?", fixture.BlockchainID).
		Update("allowlist_revision", 2); result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("advance sweep assets to revision 2: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if result := db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
		Update("allowlist_revision", 2); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance sweep checkpoint to revision 2: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "revision-rollout-test",
	})
	if err != nil {
		t.Fatalf("queue revision-2 sweep: %v", err)
	}
	if session.AllowlistRevision != 2 {
		t.Fatalf("queued revision = %d, want 2", session.AllowlistRevision)
	}
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "revision-rollout-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.AdvancePlanningPage(context.Background(), *lease, 10)
	if err != nil {
		t.Fatalf("plan wallet requested under earlier revision: %v", err)
	}
	if !page.Completed || page.Scanned != 1 || page.Enrolled != 1 || page.Skipped != 0 {
		t.Fatalf("revision-rollout planning page = %+v", page)
	}
	var item models.EVMSweepItem
	if err := db.First(&item, "session_id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.DepositWalletID != wallet.ID {
		t.Fatalf("revision-rollout item wallet = %s, want %s", item.DepositWalletID, wallet.ID)
	}
}

func TestEVMSweepPlanningStoreRejectsInconsistentCustodyIdentity(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		mutate func(*testing.T, *gorm.DB, models.DepositWallet)
	}{
		{
			name: "deposit address differs from derived wallet",
			mutate: func(t *testing.T, db *gorm.DB, wallet models.DepositWallet) {
				t.Helper()
				other := "0x2222222222222222222222222222222222222222"
				if result := db.Model(&models.Wallet{}).Where("id = ?", *wallet.WalletID).
					Update("address", other); result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("change derived wallet address: rows=%d err=%v", result.RowsAffected, result.Error)
				}
			},
		},
		{
			name: "wallet metadata belongs to another treasury",
			mutate: func(t *testing.T, db *gorm.DB, wallet models.DepositWallet) {
				t.Helper()
				var derived models.Wallet
				if err := db.First(&derived, "id = ?", *wallet.WalletID).Error; err != nil {
					t.Fatal(err)
				}
				other := "0x3333333333333333333333333333333333333333"
				if result := db.Model(&models.WalletMeta{}).Where("id = ?", derived.MetaID).
					Update("main_wallet", other); result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("change wallet treasury metadata: rows=%d err=%v", result.RowsAffected, result.Error)
				}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedOutboundAssetFixture(t, db)
			wallet := newSweepDepositWallet(t, db, fixture)
			session := newQueuedSweepSession(t, db, fixture)
			store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
			lease, err := store.ClaimPlanningForNetworks(
				context.Background(), "identity-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
			)
			if err != nil {
				t.Fatal(err)
			}
			testCase.mutate(t, db, wallet)

			if _, err := store.AdvancePlanningPage(
				context.Background(), *lease, 10,
			); !errors.Is(err, evmsweep.ErrCustodyIdentity) {
				t.Fatalf("inconsistent custody identity error = %v", err)
			}
			assertSweepPlanningItemCount(t, db, session.ID, 0)
			var persisted models.EVMSweepSession
			if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
				t.Fatal(err)
			}
			if persisted.Status != models.EVMSweepSessionStatusPlanning || persisted.PlanningCursor != nil {
				t.Fatalf("identity rejection partially advanced session: %+v", persisted)
			}
		})
	}
}

func TestEVMSweepPlanningStoreEnrolsNativeAndTokenAtOneAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, fixture)
	nativeSession := newQueuedSweepSessionForAsset(t, db, fixture, fixture.NativeAssetID)
	tokenSession := newQueuedSweepSessionForAsset(t, db, fixture, fixture.TokenAssetID)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))

	first, err := store.ClaimPlanningForNetworks(
		context.Background(), "lane-planner-a", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.ClaimPlanningForNetworks(
		context.Background(), "lane-planner-b", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		page evmsweep.PlanningPage
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, lease := range []evmsweep.PlanningLease{*first, *second} {
		lease := lease
		go func() {
			<-start
			page, pageErr := store.AdvancePlanningPage(context.Background(), lease, 10)
			results <- result{page: page, err: pageErr}
		}()
	}
	close(start)
	var enrolled, skippedPages int
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("plan concurrent asset lane: %v", result.err)
		}
		if result.page.Scanned != 1 || !result.page.Completed {
			t.Fatalf("concurrent asset planning page = %+v", result.page)
		}
		enrolled += result.page.Enrolled
		skippedPages += result.page.Skipped
	}
	if enrolled != 2 || skippedPages != 0 {
		t.Fatalf("concurrent asset planning enrolled/skipped = %d/%d, want 2/0",
			enrolled, skippedPages)
	}

	var active, skipped int64
	if err := db.Model(&models.EVMSweepItem{}).
		Where("deposit_wallet_id = ? AND status = 'queued'", wallet.ID).Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.EVMSweepItem{}).
		Where("deposit_wallet_id = ? AND status = 'skipped' AND skip_reason_code = 'address_lane_busy'", wallet.ID).
		Count(&skipped).Error; err != nil {
		t.Fatal(err)
	}
	if active != 2 || skipped != 0 {
		t.Fatalf("cross-asset lane rows active/skipped = %d/%d, sessions=%s/%s",
			active, skipped, nativeSession.ID, tokenSession.ID)
	}
}

func TestEVMSweepPlanningStoreRollsBackItemWhenCursorUpdateFails(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "rollback-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
		ALTER TABLE evm_sweep_sessions
		ADD CONSTRAINT test_evm_sweep_cursor_rollback CHECK (planning_cursor IS NULL)
	`).Error; err != nil {
		t.Fatalf("install cursor failure constraint: %v", err)
	}

	if _, err := store.AdvancePlanningPage(context.Background(), *lease, 10); err == nil {
		t.Fatal("expected cursor update failure")
	}
	assertSweepPlanningItemCount(t, db, session.ID, 0)
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusPlanning || persisted.PlanningCursor != nil ||
		persisted.LeaseOwner == nil || *persisted.LeaseOwner != lease.Owner ||
		persisted.LeaseFencingToken != lease.FencingToken {
		t.Fatalf("failed page committed partial planning state: %+v", persisted)
	}
}

func TestEVMSweepPlanningStorePolicyDriftFailsSessionAndReleasesLanes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	for range 2 {
		newSweepDepositWallet(t, db, fixture)
	}
	session := newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "drift-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.AdvancePlanningPage(context.Background(), *lease, 1)
	if err != nil || first.Completed || first.Enrolled != 1 {
		t.Fatalf("first policy-drift planning page = %+v err=%v", first, err)
	}
	if result := db.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ?", fixture.NativeAssetID).
		Update("sweep_enabled", false); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("disable planned asset: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if _, err := store.AdvancePlanningPage(context.Background(), *lease, 10); !errors.Is(err, evmsweep.ErrPolicyDrift) {
		t.Fatalf("planning policy drift error = %v", err)
	}
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusFailed || persisted.FailureCode == nil ||
		*persisted.FailureCode != "planning_policy_drift" || persisted.LeaseOwner != nil ||
		persisted.LeaseAcquiredAt != nil || persisted.LeaseExpiresAt != nil {
		t.Fatalf("policy drift terminal state = %+v", persisted)
	}
	var cancelled int64
	if err := db.Model(&models.EVMSweepItem{}).
		Where("session_id = ? AND status = ?", session.ID, models.EVMSweepItemStatusCancelled).
		Count(&cancelled).Error; err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 {
		t.Fatalf("policy drift cancelled items = %d, want 1", cancelled)
	}
}

func TestEVMSweepPlanningStoreReplicaPolicyMismatchDoesNotMutateSession(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	originalStore, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	changed, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.02", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	changedStore, _ := evmsweep.NewStore(db, changed)
	if _, err := changedStore.ClaimPlanningForNetworks(
		context.Background(), "drifted-policy-planner", time.Minute,
		[]uuid.UUID{fixture.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPlanningSession) {
		t.Fatalf("replica-local policy mismatch claim error = %v", err)
	}
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusQueued || persisted.FailureCode != nil ||
		persisted.LeaseFencingToken != 0 || persisted.AttemptCount != 0 {
		t.Fatalf("replica-local policy mismatch mutated queued session: %+v", persisted)
	}
	lease, err := originalStore.ClaimPlanningForNetworks(
		context.Background(), "matching-policy-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatalf("matching replica claim: %v", err)
	}
	if _, err := changedStore.AdvancePlanningPage(
		context.Background(), *lease, 10,
	); !errors.Is(err, evmsweep.ErrPolicyUnavailable) {
		t.Fatalf("replica-local policy mismatch page error = %v", err)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 0)
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusPlanning || persisted.PlanningCursor != nil ||
		persisted.FailureCode != nil {
		t.Fatalf("replica-local page mismatch mutated planning session: %+v", persisted)
	}
	if page, err := originalStore.AdvancePlanningPage(context.Background(), *lease, 10); err != nil || !page.Completed {
		t.Fatalf("matching replica completed plan: page=%+v err=%v", page, err)
	}
}

func TestEVMSweepPlanningStoreCheckpointUnavailabilityRemainsRetryable(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newSweepDepositWallet(t, db, fixture)
	session := newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "checkpoint-planner-a", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result := db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
		Update("scanner_stale", true); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("mark sweep checkpoint stale: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if _, err := store.AdvancePlanningPage(
		context.Background(), *lease, 10,
	); !errors.Is(err, evmsweep.ErrCheckpointUnavailable) {
		t.Fatalf("stale-checkpoint planning page error = %v", err)
	}
	assertSweepPlanningItemCount(t, db, session.ID, 0)
	if _, err := store.ClaimPlanningForNetworks(
		context.Background(), "checkpoint-planner-b", time.Minute, []uuid.UUID{fixture.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPlanningSession) {
		t.Fatalf("stale-checkpoint claim error = %v, want no eligible session", err)
	}
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	// The held-back page ended its lease and refunded its claim: the session waits queued, uncharged.
	if persisted.Status != models.EVMSweepSessionStatusQueued || persisted.FailureCode != nil ||
		persisted.AttemptCount != 0 || persisted.LeaseOwner != nil {
		t.Fatalf("checkpoint unavailability mutated planning state: %+v", persisted)
	}
	if result := db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
		Update("scanner_stale", false); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("restore sweep checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	reclaimed, err := store.ClaimPlanningForNetworks(
		context.Background(), "checkpoint-planner-c", time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil {
		t.Fatalf("reclaim after checkpoint recovery: %v", err)
	}
	if reclaimed.AttemptCount != 1 || reclaimed.FencingToken != lease.FencingToken+1 {
		t.Fatalf("checkpoint recovery lease = %+v, prior=%+v", reclaimed, lease)
	}
	if page, err := store.AdvancePlanningPage(context.Background(), *reclaimed, 10); err != nil || !page.Completed {
		t.Fatalf("complete after checkpoint recovery: page=%+v err=%v", page, err)
	}
}

func TestEVMSweepPlanningStoreFinalizesExhaustedSessionAndReleasesLanes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	for range 2 {
		newSweepDepositWallet(t, db, fixture)
	}
	session := newQueuedSweepSession(t, db, fixture)
	if result := db.Model(&models.EVMSweepSession{}).Where("id = ?", session.ID).
		Update("max_attempts", 2); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("set planning attempt limit: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	claim := func(owner string) (*evmsweep.PlanningLease, error) {
		return store.ClaimPlanningForNetworks(
			context.Background(), owner, time.Minute, []uuid.UUID{fixture.BlockchainID},
		)
	}
	expire := func() {
		if result := db.Model(&models.EVMSweepSession{}).Where("id = ?", session.ID).
			Update("lease_expires_at", gorm.Expr("lease_acquired_at + INTERVAL '1 microsecond'")); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("expire planning attempt: rows=%d err=%v", result.RowsAffected, result.Error)
		}
	}
	if _, err := claim("exhaustion-crashed-planner"); err != nil {
		t.Fatal(err)
	}
	expire()
	lease, err := claim("exhaustion-planner")
	if err != nil || lease.AttemptCount != 2 {
		t.Fatalf("second planning claim: lease=%+v err=%v", lease, err)
	}
	page, err := store.AdvancePlanningPage(context.Background(), *lease, 1)
	if err != nil || page.Completed || page.Enrolled != 1 {
		t.Fatalf("partial planning before exhaustion: page=%+v err=%v", page, err)
	}
	expire()
	if lease, err := claim("exhaustion-after-progress"); err != nil || lease.AttemptCount != 2 {
		t.Fatalf("a page that planned did not give the budget back: lease=%+v err=%v", lease, err)
	}
	expire()
	if _, err := claim("exhaustion-recovery"); !errors.Is(err, evmsweep.ErrNoPlanningSession) {
		t.Fatalf("claim after attempt exhaustion error = %v, want no planning session", err)
	}

	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusFailed || persisted.FailureCode == nil ||
		*persisted.FailureCode != "planning_attempts_exhausted" || persisted.LeaseOwner != nil {
		t.Fatalf("exhausted planning terminal state = %+v", persisted)
	}
	var cancelled int64
	if err := db.Model(&models.EVMSweepItem{}).
		Where("session_id = ? AND status = ?", session.ID, models.EVMSweepItemStatusCancelled).
		Count(&cancelled).Error; err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 {
		t.Fatalf("exhausted planning cancelled items = %d, want 1", cancelled)
	}
	if _, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "exhaustion-replacement",
	}); err != nil {
		t.Fatalf("queue replacement after attempt exhaustion: %v", err)
	}
}

func TestEVMSweepPlanningStoreAllowlistDriftFailsQueuedSession(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	session := newQueuedSweepSession(t, db, fixture)
	addSweepAllowlistRevision(t, db, fixture.BlockchainID, 2, time.Now().UTC().Add(-time.Second))
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))

	if _, err := store.ClaimPlanningForNetworks(
		context.Background(), "revision-drift-planner", time.Minute, []uuid.UUID{fixture.BlockchainID},
	); !errors.Is(err, evmsweep.ErrPolicyDrift) {
		t.Fatalf("allowlist-drift claim error = %v, want policy drift", err)
	}
	var persisted models.EVMSweepSession
	if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.EVMSweepSessionStatusFailed || persisted.FailureCode == nil ||
		*persisted.FailureCode != "planning_policy_drift" {
		t.Fatalf("allowlist-drift planning state = %+v", persisted)
	}
}

func TestEVMSweepPlanningStoreBoundsTheLease(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	newQueuedSweepSession(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))

	if _, err := store.ClaimPlanningForNetworks(
		context.Background(), "unbounded-planner", 5*time.Minute+time.Microsecond,
		[]uuid.UUID{fixture.BlockchainID},
	); err == nil {
		t.Fatal("expected overlong planning lease to be rejected")
	}
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "bounded-planner", 4*time.Minute, []uuid.UUID{fixture.BlockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("bounded planning lease = %+v err:%v", lease, err)
	}
}

func assertSweepPlanningItemCount(
	t *testing.T,
	db *gorm.DB,
	sessionID uuid.UUID,
	want int64,
) {
	t.Helper()
	var got int64
	if err := db.Model(&models.EVMSweepItem{}).Where("session_id = ?", sessionID).
		Count(&got).Error; err != nil {
		t.Fatalf("count sweep planning items: %v", err)
	}
	if got != want {
		t.Fatalf("sweep planning items = %d, want %d", got, want)
	}
}

func newPlannerDepositWallet(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	createdAt, allocatedAt time.Time,
	historyCompletedAt *time.Time,
	assetIDs ...uuid.UUID,
) models.DepositWallet {
	t.Helper()
	address := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + "00000000"
	metadata := sweepWalletMeta(t, db, fixture.BlockchainID)
	var index uint32
	if err := db.Raw(`SELECT COALESCE(MAX("index"), 0) + 1 FROM wallets WHERE meta_id = ?`, metadata.ID).
		Scan(&index).Error; err != nil {
		t.Fatal(err)
	}
	derivationPath := fmt.Sprintf("m/44'/60'/0'/0/%d", index)
	wallet := models.Wallet{
		ID: uuid.New(), Address: address, MetaID: metadata.ID, Index: index,
		DerivationPath: derivationPath, CreatedAt: createdAt, UpdatedAt: allocatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	addressType := "evm_hex"
	historyStatus := models.DepositHistorySyncStatusPending
	updatedAt := allocatedAt
	if historyCompletedAt != nil {
		historyStatus = models.DepositHistorySyncStatusCompleted
		updatedAt = *historyCompletedAt
	}
	deposit := models.DepositWallet{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		WalletID: &wallet.ID, ExternalID: "planner-" + uuid.NewString(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: historyStatus,
		HistorySyncCompletedAt: historyCompletedAt, MaxAttempts: 10,
		RequestedBy: "sweep-planning-store-test", CompletedAt: &allocatedAt,
		CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
	if err := db.Omit(clause.Associations).Create(&deposit).Error; err != nil {
		t.Fatal(err)
	}
	for _, assetID := range assetIDs {
		requested := models.DepositWalletRequestedAsset{
			DepositWalletID: deposit.ID, BlockchainID: fixture.BlockchainID,
			ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: createdAt,
		}
		if err := db.Omit(clause.Associations).Create(&requested).Error; err != nil {
			t.Fatal(err)
		}
	}
	return deposit
}

func TestEVMSweepPlanningStoreDoesNotReplanABalanceSkipUntilTheLedgerChanges(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	quiet := newSweepDepositWallet(t, db, fixture)
	funded := newSweepDepositWallet(t, db, fixture)
	busy := newSweepDepositWallet(t, db, fixture)
	swept := newSweepDepositWallet(t, db, fixture)
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	ctx := context.Background()

	plan := func(label string) models.EVMSweepSession {
		session := newQueuedSweepSessionForAsset(t, db, fixture, fixture.NativeAssetID)
		lease, err := store.ClaimPlanningForNetworks(ctx, label, time.Minute, []uuid.UUID{fixture.BlockchainID})
		if err != nil {
			t.Fatalf("%s: claim: %v", label, err)
		}
		page, err := store.AdvancePlanningPage(ctx, *lease, 10)
		if err != nil || !page.Completed {
			t.Fatalf("%s: page = %+v, %v", label, page, err)
		}
		return session
	}
	verdict := func(session models.EVMSweepSession, wallet models.DepositWallet, status, reason string) {
		t.Helper()
		var code *string
		if reason != "" {
			code = &reason
		}
		result := db.Exec(`
			UPDATE evm_sweep_items
			   SET status = ?, skip_reason_code = ?, updated_at = clock_timestamp()
			 WHERE session_id = ? AND deposit_wallet_id = ?
		`, status, code, session.ID, wallet.ID)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("record %s for the wallet: rows=%d err=%v", status, result.RowsAffected, result.Error)
		}
	}
	enrolled := func(session models.EVMSweepSession) map[uuid.UUID]bool {
		t.Helper()
		var ids []uuid.UUID
		if err := db.Model(&models.EVMSweepItem{}).Where("session_id = ?", session.ID).
			Pluck("deposit_wallet_id", &ids).Error; err != nil {
			t.Fatal(err)
		}
		set := map[uuid.UUID]bool{}
		for _, id := range ids {
			set[id] = true
		}
		return set
	}

	first := plan("first")
	if got := enrolled(first); len(got) != 4 {
		t.Fatalf("first session enrolled %d wallets, want 4", len(got))
	}
	verdict(first, quiet, "skipped", "zero_balance")
	verdict(first, funded, "skipped", "below_threshold")
	verdict(first, busy, "skipped", "address_lane_busy")
	verdict(first, swept, "skipped", "zero_balance")
	if err := completeSweepSessionRow(db, first.ID); err != nil {
		t.Fatal(err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil || checkpoint.LastBlockID == nil {
		t.Fatalf("load the planning checkpoint: %v", err)
	}
	var block models.ChainBlock
	if err := db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error; err != nil {
		t.Fatal(err)
	}
	policyID := seedNativeObservationPolicy(t, db, fixture.BlockchainID)
	seedNativeObservationEffect(t, db, fixture, funded, block, policyID, "0.5")
	seedNativeObservationEffect(t, db, fixture, swept, block, policyID, "2")
	fresh := newSweepDepositWallet(t, db, fixture)

	second := plan("second")
	got := enrolled(second)
	if got[quiet.ID] || !got[funded.ID] || !got[busy.ID] || !got[fresh.ID] || !got[swept.ID] || len(got) != 4 {
		t.Fatalf("second session enrolled quiet=%v funded=%v busy=%v fresh=%v swept=%v (%d); "+
			"want everyone but the quiet wallet", got[quiet.ID], got[funded.ID], got[busy.ID],
			got[fresh.ID], got[swept.ID], len(got))
	}
	verdict(second, swept, "cancelled", "")
	verdict(second, funded, "skipped", "zero_balance")
	verdict(second, busy, "skipped", "zero_balance")
	verdict(second, fresh, "skipped", "zero_balance")
	if err := completeSweepSessionRow(db, second.ID); err != nil {
		t.Fatal(err)
	}

	third := plan("third")
	if got := enrolled(third); len(got) != 1 || !got[swept.ID] {
		t.Fatalf("third session enrolled %d wallets (swept=%v), want only the swept one", len(got), got[swept.ID])
	}
	verdict(third, swept, "skipped", "zero_balance")
	if err := completeSweepSessionRow(db, third.ID); err != nil {
		t.Fatal(err)
	}

	// created_at is immutable, so shrink the quiet period instead of backdating the items; a wallet still for a minute
	// is held a week of quiet periods, 168 ms.
	store, _ = evmsweep.NewStore(db, sweepPolicySet(t, fixture),
		evmsweep.WithBalanceSkipQuietPeriod(time.Millisecond))
	time.Sleep(250 * time.Millisecond)
	fourth := plan("fourth")
	if got := enrolled(fourth); len(got) != 5 {
		t.Fatalf("fourth session enrolled %d wallets after every skip aged out, want 5", len(got))
	}
}

// Moves that write no effect and confirm nothing: a payment named for the wallet after the skip with no accepted arrival
// behind it, and the late-event claim's promotion. The skipped wallet waits out its hold in every session, the one Sweep
// now queues included, and is planned after it; a credited gap or an accepted arrival does not wait.
func TestABalanceMovedWithNoNewEffectOrConfirmationWaitsOutTheQuietPeriod(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	accepted := newSweepDepositWallet(t, db, fixture)
	promoted := newSweepDepositWallet(t, db, fixture)
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", fixture.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil || checkpoint.LastBlockID == nil {
		t.Fatalf("load the planning checkpoint: %v", err)
	}
	var block models.ChainBlock
	if err := db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error; err != nil {
		t.Fatal(err)
	}
	policyID := seedNativeObservationPolicy(t, db, fixture.BlockchainID)
	// Confirmed before the skip: a stranger's payment naming no wallet yet, and a history read's late event.
	seedNativeObservationEffect(t, db, fixture, accepted, block, policyID, "2")
	testutil.MustExec(t, db, `UPDATE chain_effects SET wallet_id = NULL WHERE wallet_id = ?`, accepted.WalletID)
	seedNativeObservationEffect(t, db, fixture, promoted, block, policyID, "3")
	lateEvents := `SELECT event_id FROM chain_effects WHERE wallet_id = ?`
	testutil.MustExec(t, db, `UPDATE chain_events SET status = 'observed', finality = 'provisional'
		WHERE id IN (`+lateEvents+`)`, promoted.WalletID)

	plan := func(store *evmsweep.Store, label string) map[uuid.UUID]bool {
		t.Helper()
		session := newQueuedSweepSessionForAsset(t, db, fixture, fixture.NativeAssetID)
		lease, err := store.ClaimPlanningForNetworks(context.Background(), label, time.Minute,
			[]uuid.UUID{fixture.BlockchainID})
		if err != nil {
			t.Fatalf("%s: claim: %v", label, err)
		}
		if page, err := store.AdvancePlanningPage(context.Background(), *lease, 10); err != nil || !page.Completed {
			t.Fatalf("%s: page = %+v, %v", label, page, err)
		}
		var ids []uuid.UUID
		if err := db.Model(&models.EVMSweepItem{}).Where("session_id = ?", session.ID).
			Pluck("deposit_wallet_id", &ids).Error; err != nil {
			t.Fatal(err)
		}
		testutil.MustExec(t, db, `UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'zero_balance',
			updated_at = clock_timestamp() WHERE session_id = ?`, session.ID)
		if err := completeSweepSessionRow(db, session.ID); err != nil {
			t.Fatal(err)
		}
		set := map[uuid.UUID]bool{}
		for _, id := range ids {
			set[id] = true
		}
		return set
	}
	store, _ := evmsweep.NewStore(db, sweepPolicySet(t, fixture))
	if got := plan(store, "first"); !got[accepted.ID] || !got[promoted.ID] {
		t.Fatalf("premise: the first session enrolled %v, want both wallets", got)
	}
	// What resolve-arrival's accept and the late-event claim write.
	testutil.MustExec(t, db, `UPDATE chain_effects SET wallet_id = ? WHERE wallet_id IS NULL AND address = ?`,
		accepted.WalletID, *accepted.Address)
	testutil.MustExec(t, db, `UPDATE chain_events SET status = 'canonical', finality = 'confirmed',
		updated_at = clock_timestamp() WHERE id IN (`+lateEvents+`)`, promoted.WalletID)
	if got := plan(store, "second"); got[accepted.ID] || got[promoted.ID] {
		t.Fatalf("within the quiet period a session enrolled accepted=%v promoted=%v, want neither",
			got[accepted.ID], got[promoted.ID])
	}
	store, _ = evmsweep.NewStore(db, sweepPolicySet(t, fixture), evmsweep.WithBalanceSkipQuietPeriod(time.Millisecond))
	time.Sleep(250 * time.Millisecond)
	if got := plan(store, "third"); !got[accepted.ID] || !got[promoted.ID] {
		t.Fatalf("after the quiet period a session enrolled %v, want both wallets", got)
	}
}
