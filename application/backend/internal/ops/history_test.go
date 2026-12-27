package ops

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// As the console's Retry calls it, on a console row of its own.
func resumeHistory(t *testing.T, db *gorm.DB, wallet uuid.UUID) (ResumedHistory, error) {
	t.Helper()
	const reason = "archive node provisioned"
	event := testutil.ConsoleAuditEvent(t, db, resumeHistoryConsoleAction, "wallet", wallet.String(),
		map[string]any{"reason": reason})
	return asRuntime(t, db, func(runtime *gorm.DB) (ResumedHistory, error) {
		return ResumeWalletHistory(context.Background(), runtime, ResumeHistoryRequest{WalletID: wallet,
			ConsoleDoor: ConsoleDoor{"operator:console", reason, event}})
	})
}

func requireRefusal(t *testing.T, err error, code string) {
	t.Helper()
	if refusal, ok := errors.AsType[*DoorRefusal](err); !ok || refusal.Code != code {
		t.Fatalf("got %v, want the refusal %s", err, code)
	}
}

func TestResumingAFailedWalletIsAuditedAndReversesOnlyTheFailure(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, walletID, "failed", 1)

	result, err := resumeHistory(t, db, walletID)
	if err != nil || result.NetworkID != networkID {
		t.Fatalf("resume wallet history = %+v, %v", result, err)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("history_sync_status = %q, want pending", deposit.HistorySyncStatus)
	}
	if deposit.HistorySyncFailureCode != nil || deposit.HistorySyncFailureMessage != nil {
		t.Fatal("failure columns survived the resume; the schema's CHECK ties them " +
			"to the status, so a partial reset is a row the database would refuse")
	}
	var jobs int64
	if err := db.Table("history_backfill_jobs").
		Where("deposit_wallet_id = ? AND status = 'failed'", walletID).
		Count(&jobs).Error; err != nil {
		t.Fatalf("count terminal jobs: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("terminal jobs = %d, want the failed generation preserved", jobs)
	}
	var cleared string
	if err := db.Raw(`SELECT string_agg(target_type || ' ' || (before_state ->> 'history_sync_failure_code'), ',')
		  FROM audit_events WHERE action = 'history.resume' AND target_id = ?`, walletID.String()).
		Scan(&cleared).Error; err != nil || cleared != "deposit_wallet history_evm_node_state_balance_mismatch" {
		t.Fatalf("the audit rows are %q (%v), want one that keeps the failure it cleared", cleared, err)
	}
}

// The network page's Retry: the treasury's own failure and live job go, a customer's stay.
func TestResumingAFailedTreasuryLeavesItsCustomersAlone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	customer := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, customer, "pending", 1)
	var treasury uuid.UUID
	if err := db.Raw(`UPDATE wallet_meta SET history_sync_status = 'failed', history_sync_failure_code = 'history_test',
		history_sync_failure_message = 'test' WHERE blockchain_id = ? RETURNING id`, networkID).Row().
		Scan(&treasury); err != nil {
		t.Fatal(err)
	}
	root := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/0')`, root, "treasury-"+root.String(), treasury)
	testutil.MustExec(t, db, `
		INSERT INTO history_backfill_jobs (id, wallet_id, blockchain_id, provider, stream, generation,
			frozen_upper_boundary, opaque_cursor, allowlist_revision, status, max_attempts, next_attempt_at)
		VALUES (gen_random_uuid(), ?, ?, 'test_provider', 'test_stream', 1, '{"position":1}', '{}', 1, 'pending', 10,
			clock_timestamp())`, root, networkID)

	if _, err := resumeHistory(t, db, treasury); err != nil {
		t.Fatalf("resume the treasury's history: %v", err)
	}
	var states string
	if err := db.Raw(`
		SELECT (SELECT history_sync_status FROM wallet_meta WHERE id = @treasury) || ' ' ||
		       (SELECT status FROM history_backfill_jobs WHERE wallet_id = @root) || ' ' ||
		       (SELECT history_sync_status FROM deposit_wallets WHERE id = @customer) || ' ' ||
		       (SELECT status FROM history_backfill_jobs WHERE deposit_wallet_id = @customer) || ' ' ||
		       (SELECT target_type FROM audit_events WHERE action = 'history.resume')`,
		map[string]any{"treasury": treasury, "root": root, "customer": customer}).Scan(&states).Error; err != nil ||
		states != "pending cancelled failed pending main_wallet" {
		t.Fatalf("treasury, its job, customer, its job, audit target = %s (%v)", states, err)
	}
}

func TestResumingCancelsTheStaleGenerationsLiveJobs(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "failed")
	seedHistoryOpsJob(t, db, walletID, "failed", 1)
	seedHistoryOpsStreamJob(t, db, walletID, "sibling_stream", "pending", 1)
	// Another wallet's live job must survive.
	otherID := seedHistoryOpsWallet(t, db, networkID, "pending")
	seedHistoryOpsJob(t, db, otherID, "pending", 1)

	if _, err := resumeHistory(t, db, walletID); err != nil {
		t.Fatalf("resume wallet history: %v", err)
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
		jobs[1].Stream != "test_stream" || jobs[1].Status != "failed" {
		t.Fatalf("jobs after the resume = %+v, want the retry sibling cancelled and the failed stream kept", jobs)
	}
}

func TestResumingAWalletThatDidNotFailIsRefused(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	walletID := seedHistoryOpsWallet(t, db, networkID, "pending")

	_, err := resumeHistory(t, db, walletID)
	requireRefusal(t, err, HistoryNotFailed)
	if _, err := resumeHistory(t, db, uuid.New()); !errors.Is(err, ErrConsoleDoorNotFound) {
		t.Fatalf("resuming an unknown wallet = %v, want %v", err, ErrConsoleDoorNotFound)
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
		_, err := resumeHistory(t, db, walletID)
		if tc.resumable {
			if err != nil {
				t.Fatalf("%s: resume = %v, want it to go ahead", tc.code, err)
			}
			continue
		}
		requireRefusal(t, err, HistoryAddressUsedBefore)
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
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: "hist-" + coinID.String(), Name: "History",
			Symbol: "HIS"},
		&models.Chain{ID: chainID, Code: "hist-" + chainID.String(), Name: "History",
			Symbol: "HIS", NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: networkID, ChainID: chainID, Name: "History Net",
			Symbol: "HIS", Network: models.BlockchainNetwork(models.SolanaDevnet)},
		&models.AssetAllowlistRevision{BlockchainID: networkID, Revision: 1,
			Manifest:    datatypes.JSON([]byte(`[{"asset_id":"` + assetID.String() + `"}]`)),
			ContentHash: "sha256:hist-" + networkID.String(),
			CreatedBy:   "history-ops-test", ActivatedAt: now, CreatedAt: now},
		&models.CanonicalAsset{ID: assetID, CoinID: coinID, BlockchainID: networkID,
			AssetKey: "native", Standard: models.AssetStandardNative,
			AmountModel: "atomic_integer", Decimals: &decimals,
			Identity:           datatypes.JSON([]byte(`{"kind":"native"}`)),
			RegisteredRevision: 1, CreatedAt: now,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`))},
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
		testutil.SeedCustodyRoot(t, db, metaID, networkID, address)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, DerivationIndex: uint32(siblings) + 1,
		DerivationPath: fmt.Sprintf("m/44'/0'/0'/0/%d", siblings+1),
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attached := walletID
	deposit := models.DepositWallet{
		ID: walletID, BlockchainID: networkID, ExternalID: "hist-" + walletID.String(),
		ActualAddressType: &addressType,
		Address:           &address, WalletID: &attached,
		Status:      models.DepositWalletStatusActive,
		RequestedBy: "history-ops-test", CreatedAt: now, UpdatedAt: now,
	}
	switch syncStatus {
	case "failed":
		code := "history_evm_node_state_balance_mismatch"
		message := "Wallet history synchronization cannot verify this provider response."
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusFailed
		deposit.HistorySyncFailureCode = &code
		deposit.HistorySyncFailureMessage = &message
	case "completed":
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusCompleted
		deposit.HistorySyncCompletedAt = &now
	default:
		deposit.HistorySyncStatus = models.DepositHistorySyncStatusPending
	}
	if err := db.Omit(clause.Associations).Create(&deposit).Error; err != nil {
		t.Fatalf("seed deposit wallet (%s): %v", syncStatus, err)
	}
	return walletID
}

// Job and asset snapshot in one transaction, as the enrollment writes them.
func seedHistoryOpsJob(
	t *testing.T, db *gorm.DB, walletID uuid.UUID, status string, generation int64,
) {
	t.Helper()
	seedHistoryOpsStreamJob(t, db, walletID, "test_stream", status, generation)
}

func seedHistoryOpsStreamJob(
	t *testing.T, db *gorm.DB, walletID uuid.UUID, stream, status string, generation int64,
) {
	t.Helper()
	jobID := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id,
				provider, stream, generation, frozen_upper_boundary,
				opaque_cursor, allowlist_revision, status, attempt_count, max_attempts,
				next_attempt_at, last_error, last_error_at, completed_at
			)
			SELECT ?, deposit.wallet_id, deposit.blockchain_id,
			       deposit.id, 'test_provider', ?, ?,
			       '{"position":1}'::jsonb, '{}'::jsonb, 1, ?, 0, 10,
			       CASE WHEN ? = 'pending' THEN clock_timestamp() END,
			       'history backfill failed with code history_test', clock_timestamp(),
			       CASE WHEN ? IN ('completed','failed','cancelled')
			            THEN clock_timestamp() END
			FROM deposit_wallets AS deposit
			WHERE deposit.id = ?
		`, jobID, stream, generation, status, status, status, walletID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id,
				chain_asset_id
			)
			SELECT ?, accepted.deposit_wallet_id, accepted.blockchain_id,
			       accepted.chain_asset_id
			FROM deposit_wallet_accepted_assets AS accepted
			WHERE accepted.deposit_wallet_id = ?
		`, jobID, walletID).Error
	}); err != nil {
		t.Fatalf("seed history job: %v", err)
	}
}
