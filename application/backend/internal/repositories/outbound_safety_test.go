package repositories_test

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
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

var outboundDefaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type outboundAssetFixture struct {
	BlockchainID  uuid.UUID
	NativeAssetID uuid.UUID
	TokenAssetID  uuid.UUID
}

func seedOutboundAssetFixture(t *testing.T, db *gorm.DB) outboundAssetFixture {
	t.Helper()

	nativeCoinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: nativeCoinID, Code: "outbound-native-" + uuid.NewString(), Name: "Outbound ETH",
		Symbol: "OETH", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed outbound native coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "evm-8453", Name: "Outbound dynamic EVM", Symbol: "OETH",
		NativeCoinID: &nativeCoinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed outbound EVM chain: %v", err)
	}
	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Outbound EVM Test", Symbol: "OETH",
		Network: models.BlockchainNetwork("OUTBOUND_TEST"),
	}).Error; err != nil {
		t.Fatalf("seed outbound EVM network: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		AssetCount:   0,
		ContentHash:  "sha256:outbound-" + blockchainID.String(),
		CreatedBy:    "outbound-safety-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed outbound allowlist: %v", err)
	}

	nativeDecimals := 18
	nativeAssetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: nativeAssetID, CoinID: nativeCoinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &nativeDecimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed outbound native asset: %v", err)
	}

	tokenCoinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: tokenCoinID, Code: "outbound-token-" + uuid.NewString(), Name: "Outbound USD",
		Symbol: "OUSD", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed outbound token coin: %v", err)
	}
	tokenDecimals := 6
	tokenAssetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenAssetID, CoinID: tokenCoinID, BlockchainID: blockchainID,
		AssetKey:    "evm:erc20:0x1111111111111111111111111111111111111111",
		Standard:    models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &tokenDecimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"0x1111111111111111111111111111111111111111"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed outbound token asset: %v", err)
	}

	verifiedPosition := int64(1)
	for _, assetID := range []uuid.UUID{nativeAssetID, tokenAssetID} {
		state := models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: blockchainID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			// EVM sweep stays disabled in v1 (migration 13 invariant); tests that
			// need the capability enable it explicitly.
			WithdrawEnabled: true, SweepEnabled: false, AllowlistRevision: 1,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"test":true}`)),
		}
		if err := db.Omit(clause.Associations).Create(&state).Error; err != nil {
			t.Fatalf("activate outbound asset %s: %v", assetID, err)
		}
	}
	seedHealthyOutboundCheckpoint(t, db, blockchainID)
	return outboundAssetFixture{
		BlockchainID:  blockchainID,
		NativeAssetID: nativeAssetID,
		TokenAssetID:  tokenAssetID,
	}
}

func seedHealthyOutboundCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	position, lag := int64(0), int64(0)
	hash := "0x" + strings.Repeat("1", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, Status: models.ChainBlockStatusCanonical,
		Finality:  models.ChainFinalityConfirmed,
		Metadata:  datatypes.JSON([]byte(`{"checkpoint_fixture":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("seed outbound checkpoint block: %v", err)
	}
	checkpoint := models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: "live:evm:canonical:v1",
		NextPosition: position + 1, LastBlockID: &block.ID, LastBlockHash: &hash,
		AllowlistRevision: 1, Version: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&checkpoint).Error; err != nil {
		t.Fatalf("seed outbound checkpoint: %v", err)
	}
	return checkpoint.ID
}

func createOutboundAccount(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	assetID uuid.UUID,
) models.ProjectAssetAccount {
	t.Helper()
	account := models.ProjectAssetAccount{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID: fixture.BlockchainID, ChainAssetID: assetID,
		Status:   models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	if err := db.Omit(clause.Associations).Create(&account).Error; err != nil {
		t.Fatalf("create project asset account: %v", err)
	}
	return account
}

func createOutboundAudit(t *testing.T, db *gorm.DB, action string) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	audit := models.AuditEvent{
		ID: uuid.New(), ProjectID: &outboundDefaultProjectID,
		ActorType: models.AuditActorTypeAdminUser, ActorID: "operator@example.test",
		Action: action, TargetType: "project_asset_account", TargetID: uuid.NewString(),
		Metadata: datatypes.JSON([]byte(`{"safe":true}`)), OccurredAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&audit).Error; err != nil {
		t.Fatalf("create outbound audit event: %v", err)
	}
	return audit.ID
}

func creditOutboundAccount(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	amount ledger.ExactAmount,
) models.ProjectAssetPosting {
	t.Helper()
	now := time.Now().UTC()
	auditID := createOutboundAudit(t, db, "outbound.balance.adjustment")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		ProjectID: account.ProjectID, BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionCredit,
		Amount:       amount, RawAmount: amount.String(),
		Role:         models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "operator@example.test", EffectiveAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&posting).Error; err != nil {
		t.Fatalf("credit outbound account: %v", err)
	}
	return posting
}

func createOutboundWithdrawal(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	assetID uuid.UUID,
	amount string,
) models.Withdrawal {
	t.Helper()
	now := time.Now().UTC()
	exact := ledger.MustParseExactAmount(amount)
	withdrawal := models.Withdrawal{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID: fixture.BlockchainID, ChainAssetID: assetID,
		AllowlistRevision: 1, Source: "treasury", Amount: exact, RawAmount: exact.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886e0f7030069857d2e4169ee7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "outbound-safety-test",
	}
	if err := db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create outbound withdrawal: %v", err)
	}
	return withdrawal
}

func claimOutboundWithdrawal(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, owner string) int64 {
	t.Helper()
	now := time.Now().UTC()
	result := db.Exec(`
		UPDATE withdrawals
		   SET status = 'signing',
		       attempt_count = attempt_count + 1,
		       next_attempt_at = NULL,
		       last_attempt_at = ?,
		       lease_owner = ?,
		       lease_acquired_at = ?,
		       lease_expires_at = ?,
		       lease_fencing_token = lease_fencing_token + 1,
		       updated_at = ?
		 WHERE id = ?
	`, now, owner, now, now.Add(5*time.Minute), now, withdrawalID)
	if result.Error != nil {
		t.Fatalf("claim outbound withdrawal: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("claim outbound withdrawal affected %d rows", result.RowsAffected)
	}
	var lease models.OutboundWithdrawalLease
	if err := db.First(&lease, "id = ?", withdrawalID).Error; err != nil {
		t.Fatalf("reload outbound withdrawal lease: %v", err)
	}
	return lease.LeaseFencingToken
}

func newOutboundReservation(
	account models.ProjectAssetAccount,
	withdrawal models.Withdrawal,
	purpose models.WithdrawalReservationPurpose,
	amount string,
	fence int64,
	owner string,
) models.WithdrawalReservation {
	exact := ledger.MustParseExactAmount(amount)
	return models.WithdrawalReservation{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		ProjectAssetAccountID: account.ID, ProjectID: account.ProjectID,
		BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
		Purpose: purpose, Generation: 1, Amount: exact, RawAmount: exact.String(),
		Status:                 models.WithdrawalReservationStatusActive,
		WithdrawalFencingToken: fence, ReservationToken: uuid.New(), ReservedBy: owner,
	}
}

func TestOutboundSafetyMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 8)
	for _, relation := range []string{
		"project_asset_accounts",
		"project_asset_postings",
		"withdrawal_reservations",
		"evm_account_nonce_states",
		"evm_nonce_allocations",
		"signed_transaction_intents",
		"outbound_broadcast_attempts",
		"outbound_reconciliation_cases",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect %s after migration 8 down: %v", relation, err)
		}
		if exists {
			t.Fatalf("relation %s survived migration 8 down", relation)
		}
	}
	var fenceColumn bool
	if err := db.Raw(`SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'withdrawals'
		  AND column_name = 'lease_fencing_token'
	)`).Scan(&fenceColumn).Error; err != nil {
		t.Fatalf("inspect withdrawal fence after down: %v", err)
	}
	if fenceColumn {
		t.Fatal("withdrawal lease fencing column survived migration 8 down")
	}
	for _, function := range []string{
		"protect_withdrawal_lease_fence()",
		"validate_outbound_exact_asset_amount(uuid,uuid,numeric,text)",
		"validate_new_withdrawal_reservation()",
		"allocate_evm_account_nonce()",
		"validate_signed_transaction_intent()",
		"validate_new_outbound_broadcast_attempt()",
		"validate_new_outbound_reconciliation_case()",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regprocedure(?) IS NOT NULL", function).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect function %s after down: %v", function, err)
		}
		if exists {
			t.Fatalf("function %s survived migration 8 down", function)
		}
	}
	var withdrawalStillExists bool
	if err := db.Raw("SELECT to_regclass('public.withdrawals') IS NOT NULL").Scan(&withdrawalStillExists).Error; err != nil {
		t.Fatalf("inspect withdrawals after migration 8 down: %v", err)
	}
	if !withdrawalStillExists {
		t.Fatal("migration 8 down removed the migration 6 withdrawals table")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 8)
	for _, relation := range []string{
		"project_asset_accounts",
		"project_asset_postings",
		"withdrawal_reservations",
		"evm_account_nonce_states",
		"evm_nonce_allocations",
		"signed_transaction_intents",
		"outbound_broadcast_attempts",
		"outbound_reconciliation_cases",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+relation).Scan(&exists).Error; err != nil {
			t.Fatalf("inspect %s after migration 8 reapply: %v", relation, err)
		}
		if !exists {
			t.Fatalf("relation %s missing after migration 8 reapply", relation)
		}
	}
}

func TestOutboundExactPostingsAndCrossAssetFeeReservation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	tokenAccount := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	nativeAccount := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	wantToken := ledger.MustParseExactAmount("90071992547409931234567890.123456")
	posting := creditOutboundAccount(t, db, tokenAccount, wantToken)
	creditOutboundAccount(t, db, nativeAccount, ledger.MustParseExactAmount("1.000000000000000001"))

	var balance ledger.ExactAmount
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
		FROM project_asset_postings WHERE project_asset_account_id = ?
	`, tokenAccount.ID).Row().Scan(&balance); err != nil {
		t.Fatalf("read exact project account balance: %v", err)
	}
	if balance.Cmp(wantToken) != 0 {
		t.Fatalf("project account balance = %s, want %s", balance.String(), wantToken.String())
	}

	if err := db.Model(&models.ProjectAssetPosting{}).Where("id = ?", posting.ID).
		Update("raw_amount", "1").Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("posting mutation error = %v, want append-only rejection", err)
	}
	if err := db.Where("id = ?", posting.ID).Delete(&models.ProjectAssetPosting{}).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("posting delete error = %v, want append-only rejection", err)
	}

	overPrecision := ledger.MustParseExactAmount("0.0000001")
	overPrecisionAuditID := createOutboundAudit(t, db, "outbound.balance.invalid_precision")
	err := db.Omit(clause.Associations).Create(&models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: tokenAccount.ID,
		ProjectID: tokenAccount.ProjectID, BlockchainID: tokenAccount.BlockchainID,
		ChainAssetID: tokenAccount.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionCredit,
		Amount:       overPrecision, RawAmount: overPrecision.String(),
		Role:         models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &overPrecisionAuditID, CreatedBy: "operator@example.test",
		EffectiveAt: time.Now().UTC(),
	}).Error
	if err == nil || !strings.Contains(err.Error(), "decimal precision") {
		t.Fatalf("over-precision posting error = %v, want exact asset precision rejection", err)
	}

	withdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.123456")
	const owner = "withdrawal-worker-a"
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	if err := db.Model(&models.OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).
		Update("lease_owner", "withdrawal-worker-b").Error; err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("withdrawal lease theft error = %v, want fenced ownership rejection", err)
	}
	principal := newOutboundReservation(
		tokenAccount, withdrawal, models.WithdrawalReservationPurposePrincipal,
		"25.123456", fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principal).Error; err != nil {
		t.Fatalf("create exact principal reservation: %v", err)
	}
	fee := newOutboundReservation(
		nativeAccount, withdrawal, models.WithdrawalReservationPurposeNetworkFee,
		"0.000000000000000021", fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&fee).Error; err != nil {
		t.Fatalf("create native fee reservation for token withdrawal: %v", err)
	}

	now := time.Now().UTC()
	if err := db.Model(&models.WithdrawalReservation{}).Where("id = ?", fee.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "fee_estimate_replaced",
		"released_by":         owner,
		"terminal_at":         now,
		"updated_at":          now,
	}).Error; err != nil {
		t.Fatalf("release native fee reservation: %v", err)
	}
	if err := db.Model(&models.WithdrawalReservation{}).Where("id = ?", fee.ID).
		Update("release_reason_code", "changed").Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal reservation mutation error = %v, want immutable rejection", err)
	}

	for _, column := range [][2]string{
		{"project_asset_postings", "amount"},
		{"withdrawal_reservations", "amount"},
		{"evm_account_nonce_states", "next_nonce"},
		{"evm_account_nonce_states", "observed_pending_nonce"},
		{"evm_nonce_allocations", "nonce"},
	} {
		var precision, scale sql.NullInt64
		if err := db.Raw(`
			SELECT numeric_precision, numeric_scale
			FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?
		`, column[0], column[1]).Row().Scan(&precision, &scale); err != nil {
			t.Fatalf("inspect %s.%s NUMERIC: %v", column[0], column[1], err)
		}
		if precision.Valid || scale.Valid {
			t.Fatalf("%s.%s has typmod precision=%v scale=%v; want unbounded NUMERIC", column[0], column[1], precision, scale)
		}
	}
}

func TestOutboundReservationsSerializeConcurrentSpend(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	creditOutboundAccount(t, db, account, ledger.MustParseExactAmount("100"))

	const owner = "withdrawal-worker-concurrent"
	withdrawals := []models.Withdrawal{
		createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "60"),
		createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "60"),
	}
	fences := []int64{
		claimOutboundWithdrawal(t, db, withdrawals[0].ID, owner),
		claimOutboundWithdrawal(t, db, withdrawals[1].ID, owner),
	}

	errs := make(chan error, len(withdrawals))
	var wg sync.WaitGroup
	for i := range withdrawals {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			reservation := newOutboundReservation(
				account, withdrawals[i], models.WithdrawalReservationPurposePrincipal,
				"60", fences[i], owner,
			)
			errs <- db.Omit(clause.Associations).Create(&reservation).Error
		}()
	}
	wg.Wait()
	close(errs)

	succeeded := 0
	failedInsufficient := 0
	for err := range errs {
		if err == nil {
			succeeded++
		} else if strings.Contains(err.Error(), "insufficient confirmed") {
			failedInsufficient++
		} else {
			t.Fatalf("concurrent reservation unexpected error: %v", err)
		}
	}
	if succeeded != 1 || failedInsufficient != 1 {
		t.Fatalf("concurrent reservations succeeded=%d insufficient=%d, want 1/1", succeeded, failedInsufficient)
	}
	var activeCount int64
	if err := db.Model(&models.WithdrawalReservation{}).
		Where("project_asset_account_id = ? AND status = 'active'", account.ID).
		Count(&activeCount).Error; err != nil {
		t.Fatalf("count active reservations: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("active reservation count = %d, want 1", activeCount)
	}
}

func TestOutboundNonceSigningAndAmbiguousBroadcastReconciliation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	const owner = "evm-withdrawal-worker"
	withdrawals := []models.Withdrawal{
		createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1"),
		createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "2"),
	}
	fences := []int64{
		claimOutboundWithdrawal(t, db, withdrawals[0].ID, owner),
		claimOutboundWithdrawal(t, db, withdrawals[1].ID, owner),
	}

	now := time.Now().UTC()
	nonceState := models.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		Address:              "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NextNonce:            ledger.MustParseExactAmount("7"),
		ObservedPendingNonce: ledger.MustParseExactAmount("7"),
		ObservedAt:           now, Metadata: datatypes.JSON([]byte(`{"source":"eth_getTransactionCount"}`)),
	}
	if err := db.Omit(clause.Associations).Create(&nonceState).Error; err != nil {
		t.Fatalf("create EVM nonce state: %v", err)
	}

	allocations := make([]models.EVMNonceAllocation, 2)
	errs := make(chan error, len(allocations))
	var wg sync.WaitGroup
	for i := range allocations {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			allocation := models.EVMNonceAllocation{
				ID: uuid.New(), NonceStateID: nonceState.ID,
				BlockchainID: fixture.BlockchainID, Address: nonceState.Address,
				WithdrawalID: withdrawals[i].ID, Generation: 1,
				Nonce: ledger.MustParseExactAmount("0"), AllocationFencingToken: 1,
				WithdrawalFencingToken: fences[i], AllocatedBy: owner,
				Status:   models.EVMNonceAllocationStatusAllocated,
				Metadata: datatypes.JSON([]byte(`{"test":true}`)),
			}
			err := db.Omit(clause.Associations).Create(&allocation).Error
			if err == nil {
				allocations[i] = allocation
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	succeededAllocations := 0
	rejectedInflight := 0
	for err := range errs {
		if err == nil {
			succeededAllocations++
		} else if strings.Contains(err.Error(), "uq_evm_nonce_allocations_one_nonterminal_per_state") {
			rejectedInflight++
		} else {
			t.Fatalf("concurrent EVM nonce allocation unexpected error: %v", err)
		}
	}
	if succeededAllocations != 1 || rejectedInflight != 1 {
		t.Fatalf("concurrent allocations succeeded=%d rejected=%d, want 1/1", succeededAllocations, rejectedInflight)
	}

	seen := map[string]bool{}
	seenFence := map[int64]bool{}
	successfulAllocation := -1
	for i := range allocations {
		if allocations[i].ID == uuid.Nil {
			continue
		}
		if err := db.First(&allocations[i], "id = ?", allocations[i].ID).Error; err != nil {
			t.Fatalf("reload nonce allocation %d: %v", i, err)
		}
		successfulAllocation = i
		seen[allocations[i].Nonce.String()] = true
		seenFence[allocations[i].AllocationFencingToken] = true
	}
	if successfulAllocation < 0 || !seen["7"] || !seenFence[1] || len(seen) != 1 || len(seenFence) != 1 {
		t.Fatalf("allocated nonces=%v fences=%v, want only nonce 7/fence 1", seen, seenFence)
	}
	var reloadedState models.EVMAccountNonceState
	if err := db.First(&reloadedState, "id = ?", nonceState.ID).Error; err != nil {
		t.Fatalf("reload nonce state: %v", err)
	}
	if reloadedState.NextNonce.String() != "8" || reloadedState.Version != 1 {
		t.Fatalf("nonce state next/version = %s/%d, want 8/1", reloadedState.NextNonce.String(), reloadedState.Version)
	}

	allocation := allocations[successfulAllocation]
	withdrawal := withdrawals[successfulAllocation]
	withdrawalFence := fences[successfulAllocation]
	signedBytes := []byte{0x02, 0xf8, 0x6b, 0x01, 0x07}
	digest := sha256.Sum256(signedBytes)
	txHash := "0x" + strings.Repeat("a", 64)
	staleIntent := models.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.TokenAssetID, SigningGeneration: 2,
		WithdrawalFencingToken: withdrawalFence + 1, Protocol: models.OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON([]byte(fmt.Sprintf(
			`{"nonce":%q,"from_address":%q}`,
			allocation.Nonce.String(), allocation.Address,
		))),
		EVMNonceAllocationID: &allocation.ID, TxHash: "0x" + strings.Repeat("b", 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		Serializer: "eip-1559-rlp-v1", SignerKeyReference: "kms://test/treasury",
		SignerKeyVersion: "1", SignedBy: owner, SignedAt: time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(&staleIntent).Error; err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale signed intent error = %v, want fenced rejection", err)
	}

	intent := staleIntent
	intent.ID = uuid.New()
	intent.SigningGeneration = 1
	intent.WithdrawalFencingToken = withdrawalFence
	intent.TxHash = txHash
	if err := db.Omit(clause.Associations).Create(&intent).Error; err != nil {
		t.Fatalf("persist immutable signed transaction before broadcast: %v", err)
	}
	if err := db.Model(&models.SignedTransactionIntent{}).Where("id = ?", intent.ID).
		Update("signed_transaction_bytes", []byte{0x01}).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("signed bytes mutation error = %v, want immutable rejection", err)
	}

	signedAt := time.Now().UTC()
	if err := db.Model(&models.EVMNonceAllocation{}).Where("id = ?", allocation.ID).Updates(map[string]any{
		"status":     models.EVMNonceAllocationStatusSigned,
		"signed_at":  signedAt,
		"updated_at": signedAt,
	}).Error; err != nil {
		t.Fatalf("mark nonce allocation signed: %v", err)
	}

	attempt := models.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(),
		WithdrawalFencingToken: withdrawalFence, Provider: "evm-json-rpc-primary",
		WorkerID: owner, Status: models.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{"endpoint":"primary"}`)), StartedAt: time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(&attempt).Error; err != nil {
		t.Fatalf("persist broadcast attempt before provider call: %v", err)
	}
	completedAt := time.Now().UTC()
	safeCode := "provider_timeout_outcome_unknown"
	if err := db.Model(&models.OutboundBroadcastAttempt{}).Where("id = ?", attempt.ID).Updates(map[string]any{
		"status":          models.OutboundBroadcastAttemptStatusAmbiguous,
		"safe_error_code": safeCode,
		"completed_at":    completedAt,
		"updated_at":      completedAt,
	}).Error; err != nil {
		t.Fatalf("persist ambiguous broadcast result: %v", err)
	}
	if err := db.Model(&models.OutboundBroadcastAttempt{}).Where("id = ?", attempt.ID).
		Update("safe_error_code", "changed").Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal broadcast mutation error = %v, want immutable rejection", err)
	}

	reconciliation := models.OutboundReconciliationCase{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID: fixture.BlockchainID, WithdrawalID: withdrawal.ID,
		SignedTransactionIntentID: intent.ID, BroadcastAttemptID: &attempt.ID,
		Generation: 1, ReasonCode: "ambiguous_broadcast",
		Status:      models.OutboundReconciliationStatusPending,
		MaxAttempts: 20, NextAttemptAt: outboundTimePtr(time.Now().UTC()),
		SafeContext: datatypes.JSON([]byte(`{"tx_hash_known":true}`)), CreatedBy: owner,
	}
	if err := db.Omit(clause.Associations).Create(&reconciliation).Error; err != nil {
		t.Fatalf("create durable ambiguous-broadcast reconciliation: %v", err)
	}

	claimAt := time.Now().UTC()
	result := db.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'running', attempt_count = attempt_count + 1,
		       next_attempt_at = NULL, last_attempt_at = ?, lease_owner = ?,
		       lease_acquired_at = ?, lease_expires_at = ?,
		       lease_fencing_token = lease_fencing_token + 1, updated_at = ?
		 WHERE id = ?
	`, claimAt, "reconciler-a", claimAt, claimAt.Add(5*time.Minute), claimAt, reconciliation.ID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("claim reconciliation case result rows=%d err=%v", result.RowsAffected, result.Error)
	}
	var claimedReconciliation models.OutboundReconciliationCase
	if err := db.First(&claimedReconciliation, "id = ?", reconciliation.ID).Error; err != nil {
		t.Fatalf("reload claimed reconciliation case: %v", err)
	}
	reconciliationAttempt := models.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 2, AttemptToken: uuid.New(),
		WithdrawalFencingToken:     withdrawalFence,
		ReconciliationCaseID:       &reconciliation.ID,
		ReconciliationFencingToken: &claimedReconciliation.LeaseFencingToken,
		Provider:                   "evm-json-rpc-primary", WorkerID: "reconciler-a",
		Status:      models.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{"exact_persisted_bytes":true}`)),
		StartedAt:   time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(&reconciliationAttempt).Error; err != nil {
		t.Fatalf("persist reconciliation-owned exact-intent rebroadcast: %v", err)
	}
	staleReconciliationAttempt := reconciliationAttempt
	staleReconciliationAttempt.ID = uuid.New()
	staleReconciliationAttempt.AttemptNumber = 3
	staleReconciliationAttempt.AttemptToken = uuid.New()
	staleFence := claimedReconciliation.LeaseFencingToken + 1
	staleReconciliationAttempt.ReconciliationFencingToken = &staleFence
	if err := db.Omit(clause.Associations).Create(&staleReconciliationAttempt).Error; err == nil ||
		!strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale reconciliation attempt error = %v, want fenced rejection", err)
	}
	wrongOwnerAttempt := reconciliationAttempt
	wrongOwnerAttempt.ID = uuid.New()
	wrongOwnerAttempt.AttemptNumber = 3
	wrongOwnerAttempt.AttemptToken = uuid.New()
	wrongOwnerAttempt.WorkerID = "reconciler-b"
	if err := db.Omit(clause.Associations).Create(&wrongOwnerAttempt).Error; err == nil ||
		!strings.Contains(err.Error(), "stale") {
		t.Fatalf("wrong-owner reconciliation attempt error = %v, want fenced rejection", err)
	}
	if err := db.Model(&models.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).
		Update("lease_owner", "reconciler-b").Error; err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("reconciliation lease theft error = %v, want fenced ownership rejection", err)
	}

	attentionAt := time.Now().UTC()
	if err := db.Model(&models.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).Updates(map[string]any{
		"status":                 models.OutboundReconciliationStatusOperatorAttention,
		"lease_owner":            nil,
		"lease_acquired_at":      nil,
		"lease_expires_at":       nil,
		"attention_reason_code":  "provider_and_node_disagree",
		"attention_requested_at": attentionAt,
		"updated_at":             attentionAt,
	}).Error; err != nil {
		t.Fatalf("escalate reconciliation to operator attention: %v", err)
	}
	resolutionAuditID := createOutboundAudit(t, db, "outbound.reconciliation.resolve")
	resolvedAt := time.Now().UTC()
	if err := db.Model(&models.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).Updates(map[string]any{
		"status":                    models.OutboundReconciliationStatusResolved,
		"resolution_code":           "transaction_observed_pending",
		"resolution_actor_id":       "operator@example.test",
		"resolution_audit_event_id": resolutionAuditID,
		"resolved_at":               resolvedAt,
		"updated_at":                resolvedAt,
	}).Error; err != nil {
		t.Fatalf("resolve operator attention with audit: %v", err)
	}
	if err := db.Model(&models.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).
		Update("safe_context", datatypes.JSON([]byte(`{"changed":true}`))).Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal reconciliation mutation error = %v, want immutable rejection", err)
	}
}

func outboundTimePtr(value time.Time) *time.Time { return &value }
