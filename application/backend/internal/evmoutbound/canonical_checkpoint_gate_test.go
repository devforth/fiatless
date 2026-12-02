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

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestCanonicalSendAuthorizationSerializesAheadOfScannerFence(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	request := prepared.canonicalSendRequest(fixture.blockchainID)
	sendEntered := make(chan struct{})
	releaseSend := make(chan struct{})
	authorizationDone := make(chan error, 1)
	go func() {
		authorizationDone <- fixture.store.WithCanonicalSendAuthorization(
			t.Context(), request, func(_ context.Context) error {
				close(sendEntered)
				<-releaseSend
				return nil
			},
		)
	}()
	select {
	case <-sendEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("send authorization did not acquire the checkpoint lock")
	}

	fenceDone := make(chan error, 1)
	go func() {
		// As the scanner fences: the row locked FOR UPDATE, then marked.
		fenceDone <- fixture.db.Transaction(func(fence *gorm.DB) error {
			if err := fence.Exec(`SELECT id FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ? FOR UPDATE`,
				fixture.blockchainID, "live:evm:canonical:v1").Error; err != nil {
				return err
			}
			result := fence.Model(&models.ChainSyncCheckpoint{}).
				Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
				Updates(map[string]any{
					"scanner_stale": true, "scanner_lag": nil,
					"last_error": "reorg_projection_pending", "updated_at": databaseTime(t, fixture.db),
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errors.New("scanner fence updated no checkpoint")
			}
			return nil
		})
	}()
	select {
	case err := <-fenceDone:
		close(releaseSend)
		t.Fatalf("scanner fence passed an authorized send lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseSend)
	if err := <-authorizationDone; err != nil {
		t.Fatalf("authorized send failed: %v", err)
	}
	if err := <-fenceDone; err != nil {
		t.Fatalf("persist scanner fence after send: %v", err)
	}

	invoked := false
	err := fixture.store.WithCanonicalSendAuthorization(
		t.Context(), request, func(context.Context) error {
			invoked = true
			return nil
		},
	)
	if !errors.Is(err, ErrCanonicalCheckpointUnavailable) || invoked {
		t.Fatalf("post-fence authorization = invoked:%t err:%v", invoked, err)
	}
}

func TestCanonicalSendAuthorizationRequiresCaughtUpCheckpoint(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Update("scanner_lag", int64(1))
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("make canonical checkpoint lag: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	invoked := false
	err := fixture.store.WithCanonicalSendAuthorization(
		t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
		func(context.Context) error { invoked = true; return nil },
	)
	if !errors.Is(err, ErrCanonicalCheckpointUnavailable) || invoked {
		t.Fatalf("lagging authorization = invoked:%t err:%v", invoked, err)
	}
	result = fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Update("scanner_lag", int64(0))
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("catch up canonical checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	err = fixture.store.WithCanonicalSendAuthorization(
		t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
		func(context.Context) error { invoked = true; return nil },
	)
	if err != nil || !invoked {
		t.Fatalf("caught-up authorization = invoked:%t err:%v", invoked, err)
	}
}

func TestInitialCanonicalSendDeferralIsExactIdempotent(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	for attempt := 1; attempt <= 2; attempt++ {
		if err := fixture.store.DeferInitialBroadcast(t.Context(), prepared, time.Second, canonicalSendDeferredCode); err != nil {
			t.Fatalf("defer initial canonical send replay %d: %v", attempt, err)
		}
	}
	if got := count(t, fixture, &OutboundBroadcastAttempt{},
		"id = ? AND status = 'rejected' AND safe_error_code = ?",
		prepared.BroadcastAttemptID, canonicalSendDeferredCode); got != 1 {
		t.Fatalf("exact deferred initial attempts = %d, want 1", got)
	}
	if got := count(t, fixture, &OutboundReconciliationCase{},
		"withdrawal_id = ? AND reason_code = 'canonical_admission_deferred' AND attempt_count = 0",
		prepared.WithdrawalID); got != 1 {
		t.Fatalf("exact deferred initial reconciliation cases = %d, want 1", got)
	}
}

func TestCanonicalSendAuthorizationReadsReorgReversalAfterAccountLockWait(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	reversalInserted := make(chan struct{})
	releaseReversal := make(chan struct{})
	reversalDone := make(chan error, 1)
	go func() {
		reversalDone <- fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := insertCanonicalSendPrincipalReversal(tx, prepared); err != nil {
				return err
			}
			close(reversalInserted)
			<-releaseReversal
			return nil
		})
	}()
	<-reversalInserted

	invoked := false
	authorizationDone := make(chan error, 1)
	go func() {
		authorizationDone <- fixture.store.WithCanonicalSendAuthorization(
			t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
			func(context.Context) error { invoked = true; return nil },
		)
	}()
	select {
	case err := <-authorizationDone:
		close(releaseReversal)
		t.Fatalf("authorization bypassed in-flight reversal account lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseReversal)
	if err := <-reversalDone; err != nil {
		t.Fatalf("commit prepared-funds reversal: %v", err)
	}
	if err := <-authorizationDone; !errors.Is(err, ErrProjectInsolvent) || invoked {
		t.Fatalf("post-reversal authorization = invoked:%t err:%v", invoked, err)
	}
}

// Bytes a node may already hold go out again over reverted funds; bytes no node was given stay refused.
func TestReconciliationSendAuthorizationRefusesRevertedFundsOnlyForBytesNeverSent(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		seed func(preparationFixture, PreparedSignedAttempt) error
		want error
	}{
		{"the first send went unanswered", func(fixture preparationFixture, prepared PreparedSignedAttempt) error {
			return fixture.store.MarkBroadcastAmbiguous(t.Context(), prepared, "seed_reconciliation_after_reorg")
		}, nil},
		{"the first send was refused unsent", func(fixture preparationFixture, prepared PreparedSignedAttempt) error {
			return fixture.store.DeferInitialBroadcast(t.Context(), prepared, 0, canonicalSendDeferredCode)
		}, ErrProjectInsolvent},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, prepared := prepareCanonicalSendAuthorization(t)
			if err := test.seed(fixture, prepared); err != nil {
				t.Fatal(err)
			}
			if err := fixture.db.Transaction(func(tx *gorm.DB) error {
				return insertCanonicalSendPrincipalReversal(tx, prepared)
			}); err != nil {
				t.Fatalf("reverse prepared reconciliation funds: %v", err)
			}
			lease, err := fixture.store.claimReconciliationAllNetworks(
				t.Context(), "reverted-funds-reconciliation", time.Minute,
			)
			if err != nil {
				t.Fatal(err)
			}
			rebroadcast, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
			if err != nil {
				t.Fatal(err)
			}
			invoked := false
			err = fixture.store.WithCanonicalSendAuthorization(
				t.Context(), rebroadcast.canonicalSendRequest(),
				func(context.Context) error { invoked = true; return nil },
			)
			if !errors.Is(err, test.want) || invoked != (test.want == nil) {
				t.Fatalf("reverted-funds reconciliation authorization = invoked:%t err:%v, want %v",
					invoked, err, test.want)
			}
		})
	}
}

func TestInitialSendAuthorizationDeniesNewRevisionThatDisablesSignedAsset(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	promoteCanonicalSendDisabledRevision(t, fixture)
	invoked := false
	err := fixture.store.WithCanonicalSendAuthorization(
		t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
		func(context.Context) error { invoked = true; return nil },
	)
	if !errors.Is(err, ErrCanonicalSendAdmissionDenied) || invoked {
		t.Fatalf("revision-drift initial authorization = invoked:%t err:%v", invoked, err)
	}
}

// A prepared payout whose token, or the native coin that pays its fee, was switched off since is not sent.
func TestASendOfAnAssetSwitchedOffSinceItsPreparationIsDenied(t *testing.T) {
	t.Parallel()
	for name, asset := range map[string]func(preparationFixture) uuid.UUID{
		"token":    func(f preparationFixture) uuid.UUID { return f.tokenAssetID },
		"fee coin": func(f preparationFixture) uuid.UUID { return f.nativeAssetID },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture, prepared := prepareCanonicalSendAuthorization(t)
			switchOffPayouts(t, fixture, asset(fixture))
			invoked := false
			err := fixture.store.WithCanonicalSendAuthorization(
				t.Context(), prepared.canonicalSendRequest(fixture.blockchainID),
				func(context.Context) error { invoked = true; return nil },
			)
			if !errors.Is(err, ErrCanonicalSendAdmissionDenied) || invoked {
				t.Fatalf("a send whose %s was switched off = invoked:%t err:%v", name, invoked, err)
			}
		})
	}
}

// A reconciliation case is claimed only while its network's scanner is healthy, as a payout is.
func TestAReconciliationWaitsForAHealthyScanner(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	if err := fixture.store.MarkBroadcastAmbiguous(t.Context(), prepared, "seed_scanner_wait_reconciliation"); err != nil {
		t.Fatal(err)
	}
	testutil.SetCheckpoint(t, fixture.db, fixture.blockchainID, "live:evm:canonical:v1", "scanner_stale = true")
	if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "scanner-wait", time.Minute); !errors.Is(err,
		ErrNoReconciliationWork) {
		t.Fatalf("a reconciliation under a stale scanner = %v, want it left unclaimed", err)
	}
	testutil.SetCheckpoint(t, fixture.db, fixture.blockchainID, "live:evm:canonical:v1", "scanner_stale = false")
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "scanner-wait", time.Minute)
	if err != nil || lease.CaseID == uuid.Nil {
		t.Fatalf("the reconciliation once its scanner is healthy = %+v, %v", lease, err)
	}
}

func TestReconciliationSendAuthorizationDeniesNewRevisionThatDisablesSignedAsset(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	if err := fixture.store.MarkBroadcastAmbiguous(
		t.Context(), prepared, "seed_revision_drift_reconciliation",
	); err != nil {
		t.Fatal(err)
	}
	lease, err := fixture.store.claimReconciliationAllNetworks(
		t.Context(), "revision-drift-reconciliation", time.Minute,
	)
	if err != nil {
		t.Fatal(err)
	}
	rebroadcast, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
	if err != nil {
		t.Fatal(err)
	}
	promoteCanonicalSendDisabledRevision(t, fixture)
	invoked := false
	err = fixture.store.WithCanonicalSendAuthorization(
		t.Context(), rebroadcast.canonicalSendRequest(),
		func(context.Context) error { invoked = true; return nil },
	)
	if !errors.Is(err, ErrCanonicalSendAdmissionDenied) || invoked {
		t.Fatalf("revision-drift reconciliation authorization = invoked:%t err:%v", invoked, err)
	}
}

func promoteCanonicalSendDisabledRevision(t *testing.T, fixture preparationFixture) {
	t.Helper()
	now := databaseTime(t, fixture.db)
	createModel(t, fixture.db, &models.AssetAllowlistRevision{
		BlockchainID: fixture.blockchainID, Revision: 2,
		Manifest:    datatypes.JSON([]byte(`[]`)),
		ContentHash: "sha256:canonical-send-disabled-" + fixture.blockchainID.String(),
		CreatedBy:   "canonical-send-revision-test", ActivatedAt: now,
	})
	result := fixture.db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ?", fixture.blockchainID).
		Updates(map[string]any{"withdraw_enabled": false, "updated_at": now})
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("disable signed assets at revision 2: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	result = fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{"allowlist_revision": int64(2), "updated_at": now})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("publish healthy revision-2 checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}

func insertCanonicalSendPrincipalReversal(tx *gorm.DB, prepared PreparedSignedAttempt) error {
	var original models.ProjectAssetPosting
	if err := tx.First(
		&original,
		"project_asset_account_id = (SELECT project_asset_account_id FROM withdrawal_reservations WHERE id = ?) AND direction = 'credit'",
		prepared.PrincipalReservationID,
	).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	audit := models.AuditEvent{
		ID: uuid.New(), ActorType: models.AuditActorTypeSystem,
		ActorID: "canonical-send-reorg-test", Action: "canonical_send.reorg_reversal",
		TargetType: "project_asset_posting", TargetID: original.ID.String(),
		Metadata: datatypes.JSON([]byte(`{"test":true}`)), OccurredAt: now,
	}
	if err := tx.Create(&audit).Error; err != nil {
		return err
	}
	reversal := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: original.ProjectAssetAccountID,
		BlockchainID: original.BlockchainID,
		ChainAssetID: original.ChainAssetID, Direction: models.ProjectAssetPostingDirectionDebit,
		Amount: original.Amount, RawAmount: original.RawAmount,
		Role: models.ProjectAssetPostingRoleReversal, SourceType: models.ProjectAssetPostingSourceReversal,
		AuditEventID: &audit.ID, ReversesPostingID: &original.ID,
		CreatedBy: "canonical-send-reorg-test", EffectiveAt: now,
	}
	return tx.Create(&reversal).Error
}

func prepareCanonicalSendAuthorization(t *testing.T) (preparationFixture, PreparedSignedAttempt) {
	t.Helper()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
			ProviderID: preparationProviderID,
		},
	)
	if err != nil {
		t.Fatalf("prepare canonical send authorization fixture: %v", err)
	}
	return fixture, prepared
}

// A send's solvency reads each account's posted total by key, not every posting once per send: 2,000 more postings on
// the principal account are not read, and the send is still covered.
func TestCanonicalSendSolvencyReadsThePostedTotalNotThePostings(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	var admission canonicalSendAdmission
	if err := fixture.db.Raw(`
		SELECT principal.project_asset_account_id AS principal_account_id,
		       fee.project_asset_account_id AS fee_account_id
		  FROM withdrawal_reservations AS principal, withdrawal_reservations AS fee
		 WHERE principal.id = ? AND fee.id = ?`, prepared.PrincipalReservationID, prepared.FeeReservationID).
		Scan(&admission).Error; err != nil || admission.PrincipalAccountID == uuid.Nil {
		t.Fatalf("read the send's accounts: %+v, %v", admission, err)
	}
	if err := fixture.db.Exec(`
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    SELECT gen_random_uuid(), 'admin_user', 'operator@example.test', 'evm.solvency.adjustment',
		           'project_asset_account', ?, '{"safe":true}'::jsonb, now()
		      FROM generate_series(1, 2000)
		    RETURNING id)
		INSERT INTO project_asset_postings (id, project_asset_account_id, blockchain_id, chain_asset_id, direction,
		    amount, raw_amount, role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit', 0.000001,
		       '0.000001', 'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM audit, project_asset_accounts AS account WHERE account.id = ?`,
		admission.PrincipalAccountID.String(), admission.PrincipalAccountID).Error; err != nil {
		t.Fatal(err)
	}
	const reads = `SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		WHERE relname = 'project_asset_postings'`
	var before, after int64
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(reads).Row().Scan(&before); err != nil {
			return err
		}
		if err := requireCanonicalSendSolvency(tx, admission); err != nil {
			return err
		}
		return tx.Raw(reads).Row().Scan(&after)
	}); err != nil || after != before {
		t.Fatalf("the send's solvency = %v after reading %d postings, want covered reading none", err, after-before)
	}
}
