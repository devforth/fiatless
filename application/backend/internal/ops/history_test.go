package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

func TestHistoryStatusSeparatesTheStatesThatLookIdentical(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	pending := seedHistoryOpsWallet(t, db, networkID, "pending")
	retrying := seedHistoryOpsWallet(t, db, networkID, "pending")
	failed := seedHistoryOpsWallet(t, db, networkID, "failed")
	completed := seedHistoryOpsWallet(t, db, networkID, "completed")
	seedHistoryOpsJob(t, db, networkID, retrying, "retry", 1)

	status, err := ReadHistoryStatus(context.Background(), db)
	if err != nil {
		t.Fatalf("read history status: %v", err)
	}
	var network HistoryNetworkStatus
	for _, candidate := range status.Networks {
		if candidate.BlockchainID == networkID {
			network = candidate
		}
	}
	if network.Pending != 2 || network.Failed != 1 || network.Completed != 1 {
		t.Fatalf("counts = %+v, want 2 pending / 1 failed / 1 completed", network)
	}
	if network.Retrying != 1 {
		t.Fatalf("retrying = %d, want 1; a wallet looping on retries reads as an "+
			"ordinary 'pending' one and would never be investigated", network.Retrying)
	}
	if len(status.Failures) != 1 || status.Failures[0].DepositWalletID != failed {
		t.Fatalf("failures = %+v, want exactly the failed wallet %s",
			status.Failures, failed)
	}
	if status.Failures[0].FailureCode == "" {
		t.Fatal("the failure carries no code; an operator cannot decide whether " +
			"resuming would hit the same wall")
	}
	_ = pending
	_ = completed

	var output bytes.Buffer
	if err := Run(context.Background(), db, Dependencies{}, &output, []string{"history"}); err != nil {
		t.Fatalf("history command: %v", err)
	}
	if !strings.Contains(output.String(), failed.String()) {
		t.Fatalf("the history command did not print the failed wallet:\n%s", output.String())
	}
}

// The dead generation stays dead after history-resume; DEAD must clear once a newer generation exists.
func TestDeadCountsOnlyWalletsNoNewerGenerationReplaced(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	resumed := seedHistoryOpsWallet(t, db, networkID, "completed")
	seedHistoryOpsJob(t, db, networkID, resumed, "dead", 1)
	seedHistoryOpsJob(t, db, networkID, resumed, "completed", 2)
	stuck := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, networkID, stuck, "dead", 1)

	status, err := ReadHistoryStatus(context.Background(), db)
	if err != nil {
		t.Fatalf("read history status: %v", err)
	}
	for _, network := range status.Networks {
		if network.BlockchainID == networkID && (network.Dead != 1 || network.Completed != 1) {
			t.Fatalf("counts = %+v, want 1 dead (only the wallet nothing walked again) and 1 completed", network)
		}
	}
}

func TestResumingAFailedWalletIsAuditedAndReversesOnlyTheFailure(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, networkID, walletID, "dead", 1)

	result, err := ResumeWalletHistory(context.Background(), db, ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator", Reason: "archive node provisioned",
	})
	if err != nil {
		t.Fatalf("resume wallet history: %v", err)
	}
	if result.AuditEventID == uuid.Nil {
		t.Fatal("no audit event was recorded for an operator state change")
	}
	if result.FailureCode != "history_solana_ledger_floor_incomplete" {
		t.Fatalf("cleared code = %q, want the failure the operator is deciding about",
			result.FailureCode)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("history_sync_status = %q, want pending", deposit.HistorySyncStatus)
	}
	if deposit.HistorySyncFailureCode != nil || deposit.HistorySyncFailureMessage != nil ||
		deposit.HistorySyncFailureRetryable != nil {
		t.Fatal("failure columns survived the resume; migration 1's CHECK ties them " +
			"to the status, so a partial reset is a row the database would refuse")
	}
	var jobs int64
	if err := db.Table("history_backfill_jobs").
		Where("deposit_wallet_id = ? AND status = 'dead'", walletID).
		Count(&jobs).Error; err != nil {
		t.Fatalf("count terminal jobs: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("terminal jobs = %d, want the failed generation preserved", jobs)
	}
	var audits int64
	if err := db.Table("audit_events").
		Where("action = 'history.resume' AND target_id = ?", walletID.String()).
		Count(&audits).Error; err != nil {
		t.Fatalf("count audit events: %v", err)
	}
	if audits != 1 {
		t.Fatalf("audit events = %d, want exactly one", audits)
	}
}

func TestResumingCancelsTheStaleGenerationsLiveJobs(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, networkID, walletID, "dead", 1)
	seedHistoryOpsStreamJob(t, db, networkID, walletID, "sibling_stream", "retry", 1)
	// Another wallet's live job must survive.
	otherID := seedHistoryOpsWallet(t, db, networkID, "pending")
	seedHistoryOpsJob(t, db, networkID, otherID, "pending", 1)

	result, err := ResumeWalletHistory(context.Background(), db, ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator", Reason: "archive node provisioned",
	})
	if err != nil {
		t.Fatalf("resume wallet history: %v", err)
	}
	if result.CancelledJobs != 1 {
		t.Fatalf("cancelled jobs = %d, want the retry sibling", result.CancelledJobs)
	}
	var otherStatus string
	if err := db.Table("history_backfill_jobs").Where("deposit_wallet_id = ?", otherID).
		Pluck("status", &otherStatus).Error; err != nil || otherStatus != "pending" {
		t.Fatalf("the other wallet's job = %q, %v; want pending and untouched", otherStatus, err)
	}
	var jobs []struct {
		Stream string `gorm:"column:stream"`
		Status string `gorm:"column:status"`
	}
	if err := db.Table("history_backfill_jobs").Select("stream, status").
		Where("deposit_wallet_id = ?", walletID).Order("stream").Scan(&jobs).Error; err != nil {
		t.Fatalf("read jobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].Stream != "sibling_stream" || jobs[0].Status != "cancelled" ||
		jobs[1].Stream != "test_stream" || jobs[1].Status != "dead" {
		t.Fatalf("jobs after the resume = %+v, want the retry sibling cancelled and the dead stream kept", jobs)
	}
}

func TestResumingAWalletThatDidNotFailIsRefused(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "pending")

	_, err := ResumeWalletHistory(context.Background(), db, ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator", Reason: "guessing",
	})
	if !errors.Is(err, ErrHistoryNotFailed) {
		t.Fatalf("got %v, want ErrHistoryNotFailed", err)
	}
	for _, missing := range []ResumeHistoryRequest{
		{DepositWalletID: walletID, Reason: "no operator"},
		{DepositWalletID: walletID, Operator: "operator"},
		{Operator: "operator", Reason: "no wallet"},
	} {
		if _, err := ResumeWalletHistory(context.Background(), db, missing); err == nil {
			t.Fatalf("an unaccountable resume was accepted: %+v", missing)
		}
	}
}

// A nonce or code never returns to zero, so no later walk can make that address fresh.
func TestResumingAnAddressThatFailedTheFreshnessCheckIsRefused(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	for _, tc := range []struct {
		code      string
		resumable bool
	}{
		{"history_evm_node_state_nonce_nonzero", false},
		{"history_evm_node_state_code_present", false},
		// Activity at or below the floor stays there; a node that later prunes it would answer fresh.
		{"history_address_used_before", false},
		// A balance is proved again on the next walk.
		{"history_evm_node_state_balance_mismatch", true},
	} {
		walletID := seedHistoryOpsWallet(t, db, networkID, "failed")
		testutil.MustExec(t, db, `UPDATE deposit_wallets SET history_sync_failure_code = ? WHERE id = ?`,
			tc.code, walletID)
		_, err := ResumeWalletHistory(context.Background(), db, ResumeHistoryRequest{
			DepositWalletID: walletID, Operator: "operator", Reason: "try again",
		})
		if tc.resumable {
			if err != nil {
				t.Fatalf("%s: resume = %v, want it to go ahead", tc.code, err)
			}
			continue
		}
		if !errors.Is(err, ErrHistoryNeverFresh) {
			t.Fatalf("%s: resume = %v, want ErrHistoryNeverFresh", tc.code, err)
		}
		var status string
		if err := db.Table("deposit_wallets").Where("id = ?", walletID).
			Pluck("history_sync_status", &status).Error; err != nil || status != "failed" {
			t.Fatalf("%s: the refused resume left the wallet %q (%v), want failed", tc.code, status, err)
		}
		var audits int64
		if err := db.Table("audit_events").Where("action = 'history.resume' AND target_id = ?",
			walletID.String()).Count(&audits).Error; err != nil || audits != 0 {
			t.Fatalf("%s: a refused resume wrote %d audit events (%v)", tc.code, audits, err)
		}
	}
}

func seedHistoryOpsNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID, networkID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	decimals := 9
	verified := int64(1)
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: "hist-" + coinID.String(), Name: "History",
			Symbol: "HIS"},
		&models.Chain{ID: chainID, Code: "hist-" + chainID.String(), Name: "History",
			Symbol: "HIS", NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: networkID, ChainID: chainID, Name: "History Net",
			Symbol: "HIS", Network: models.BlockchainNetwork(models.SolanaDevnet)},
		&models.AssetAllowlistRevision{BlockchainID: networkID, Revision: 1,
			Manifest:   datatypes.JSON([]byte(`[{"asset_id":"` + assetID.String() + `"}]`)),
			AssetCount: 1, ContentHash: "sha256:hist-" + networkID.String(),
			CreatedBy: "history-ops-test", ActivatedAt: now, CreatedAt: now},
		&models.CanonicalAsset{ID: assetID, CoinID: coinID, BlockchainID: networkID,
			AssetKey: "native", Standard: models.AssetStandardNative,
			AmountModel: "atomic_integer", Decimals: &decimals,
			Identity:           datatypes.JSON([]byte(`{"kind":"native"}`)),
			RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now},
		// The requested-asset trigger reads chain_asset_states; without an active deposit-enabled row it refuses misleadingly.
		&models.ChainAssetState{ChainAssetID: assetID, BlockchainID: networkID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			AllowlistRevision: 1, VerifiedPosition: &verified,
			Verification: datatypes.JSON([]byte(`{"test":true}`))},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
	return networkID
}

func seedHistoryOpsWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, syncStatus string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID := uuid.New()
	address := "addr-" + walletID.String()
	addressType := "test_address"
	// wallet_meta is unique per blockchain: every wallet here shares one row, as in production.
	var existing []models.WalletMeta
	if err := db.Where("blockchain_id = ?", networkID).Find(&existing).Error; err != nil {
		t.Fatalf("read wallet meta: %v", err)
	}
	var metaID uuid.UUID
	if len(existing) > 0 {
		metaID = existing[0].ID
	}
	var siblings int64
	if err := db.Table("wallets").Where("meta_id = ?", metaID).Count(&siblings).Error; err != nil {
		t.Fatalf("count wallets on this meta: %v", err)
	}
	if metaID == uuid.Nil {
		metaID = uuid.New()
		if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
			ID: metaID, MainWallet: address, BlockchainID: networkID,
		}).Error; err != nil {
			t.Fatalf("seed wallet meta: %v", err)
		}
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: uint32(siblings) + 1,
		DerivationPath: fmt.Sprintf("m/44'/0'/0'/0/%d", siblings+1),
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attached := walletID
	deposit := models.DepositWallet{
		ID: walletID, BlockchainID: networkID, ExternalID: "hist-" + walletID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType,
		Address: &address, WalletID: &attached,
		Status:      models.DepositWalletStatusActive,
		MaxAttempts: 5, CompletedAt: &now,
		RequestedBy: "history-ops-test", CreatedAt: now, UpdatedAt: now,
	}
	switch syncStatus {
	case "failed":
		code := "history_solana_ledger_floor_incomplete"
		message := "Wallet history synchronization cannot verify this provider response."
		retryable := false
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusFailed
		deposit.HistorySyncFailureCode = &code
		deposit.HistorySyncFailureMessage = &message
		deposit.HistorySyncFailureRetryable = &retryable
	case "completed":
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusCompleted
		deposit.HistorySyncCompletedAt = &now
	default:
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusPending
	}
	if err := db.Omit(clause.Associations).Create(&deposit).Error; err != nil {
		t.Fatalf("seed deposit wallet (%s): %v", syncStatus, err)
	}
	if err := db.Exec(`
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision
		)
		SELECT ?, ?, asset.id, 1 FROM chain_assets AS asset
		WHERE asset.blockchain_id = ? AND asset.asset_key = 'native'
	`, walletID, networkID, networkID).Error; err != nil {
		t.Fatalf("seed requested asset: %v", err)
	}
	return walletID
}

// Job and asset snapshot in one transaction: a deferred trigger refuses a snapshot-less job at commit.
func seedHistoryOpsJob(
	t *testing.T, db *gorm.DB, networkID, walletID uuid.UUID, status string, generation int64,
) {
	t.Helper()
	seedHistoryOpsStreamJob(t, db, networkID, walletID, "test_stream", status, generation)
}

func seedHistoryOpsStreamJob(
	t *testing.T, db *gorm.DB, networkID, walletID uuid.UUID, stream, status string, generation int64,
) {
	t.Helper()
	jobID := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id,
				provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
				opaque_cursor, allowlist_revision, status, attempt_count, max_attempts,
				next_attempt_at, last_error, last_error_at, completed_at
			)
			SELECT ?, deposit.wallet_id, deposit.blockchain_id,
			       deposit.id, 'test_provider', ?, ?,
			       '{"position":1}'::jsonb, clock_timestamp(), '{}'::jsonb, 1, ?, 0, 10,
			       CASE WHEN ? IN ('pending','retry') THEN clock_timestamp() END,
			       'history backfill failed with code history_test', clock_timestamp(),
			       CASE WHEN ? IN ('completed','failed','dead','cancelled')
			            THEN clock_timestamp() END
			FROM deposit_wallets AS deposit
			WHERE deposit.id = ?
		`, jobID, stream, generation, status, status, status, walletID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id,
				chain_asset_id, allowlist_revision
			)
			SELECT ?, requested.deposit_wallet_id, requested.blockchain_id,
			       requested.chain_asset_id, requested.allowlist_revision
			FROM deposit_wallet_requested_assets AS requested
			WHERE requested.deposit_wallet_id = ?
		`, jobID, walletID).Error
	}); err != nil {
		t.Fatalf("seed history job: %v", err)
	}
}
