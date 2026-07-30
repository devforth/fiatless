package repositories_test

import (
	"crypto/sha256"
	"strings"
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

const outboundSettlementSigner = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type outboundSettlementScenario struct {
	fixture              outboundAssetFixture
	principalAccount     models.ProjectAssetAccount
	nativeAccount        models.ProjectAssetAccount
	withdrawal           models.Withdrawal
	principalReservation models.WithdrawalReservation
	feeReservation       models.WithdrawalReservation
	transaction          models.ChainTransaction
	block                models.ChainBlock
	principalRawAtomic   string
	fee                  ledger.ExactAmount
	feeRawAtomic         string
}

// TestOneChainTransactionCarriesBothProjectRoles was the migration-11 round trip.
//
// Its first half seeded a pre-v11 transaction, upgraded, and checked the migration
// had backfilled a role row. That backfill has no referent on a fresh install. The
// property underneath it is live and is asserted here instead: a project's view of
// one chain transaction can hold BOTH a deposit and a withdrawal role at once, and
// the older single-source compatibility row keeps its original source.
//
// The setup no longer crosses a version boundary because it does not need to: the
// compatibility row and the role row mirror each other through
// project_chain_transactions_role_mirror and
// project_chain_transaction_roles_compatibility_mirror, so inserting one produces
// the other exactly as the backfill did.
func TestOneChainTransactionCarriesBothProjectRoles(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertMigration11Shape(t, db, true)

	fixture := seedOutboundAssetFixture(t, db)
	policyID := uuid.New()
	required := int64(1)
	createConfirmationPolicy(t, db, policyID, fixture.BlockchainID, 1,
		models.ConfirmationPolicyModeCount, &required, nil)
	transaction := newDetectedCountTransaction(
		fixture.BlockchainID, policyID, 1, required, "role-mirror-"+uuid.NewString())
	if err := db.Omit(
		clause.Associations, "Succeeded", "CanonicalityGeneration",
	).Create(&transaction).Error; err != nil {
		t.Fatalf("create chain transaction: %v", err)
	}
	compatibility := models.ProjectChainTransaction{
		ProjectID: outboundDefaultProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.BlockchainID, Source: models.ProjectTransactionSourceDeposit,
	}
	if err := db.Omit(clause.Associations).Create(&compatibility).Error; err != nil {
		t.Fatalf("create compatibility visibility: %v", err)
	}

	var backfilled models.ProjectChainTransactionRole
	if err := db.First(&backfilled,
		"project_id = ? AND chain_transaction_id = ? AND role = ?",
		outboundDefaultProjectID, transaction.ID, models.ProjectTransactionSourceDeposit,
	).Error; err != nil {
		t.Fatalf("the role mirror did not produce a deposit role: %v", err)
	}

	withdrawalRole := models.ProjectChainTransactionRole{
		ProjectID: outboundDefaultProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.BlockchainID, Role: models.ProjectTransactionSourceWithdrawal,
	}
	if err := db.Omit(clause.Associations).Create(&withdrawalRole).Error; err != nil {
		t.Fatalf("append second role: %v", err)
	}
	var roleCount int64
	if err := db.Model(&models.ProjectChainTransactionRole{}).
		Where("project_id = ? AND chain_transaction_id = ?", outboundDefaultProjectID, transaction.ID).
		Count(&roleCount).Error; err != nil {
		t.Fatalf("count coexisting transaction roles: %v", err)
	}
	if roleCount != 2 {
		t.Fatalf("transaction role count = %d, want 2", roleCount)
	}
	var retainedCompatibility models.ProjectChainTransaction
	if err := db.First(&retainedCompatibility,
		"project_id = ? AND chain_transaction_id = ?", outboundDefaultProjectID, transaction.ID,
	).Error; err != nil {
		t.Fatalf("load retained compatibility visibility: %v", err)
	}
	if retainedCompatibility.Source != models.ProjectTransactionSourceDeposit {
		t.Fatalf("compatibility source = %q, want original deposit", retainedCompatibility.Source)
	}
	if err := db.Model(&models.ProjectChainTransactionRole{}).
		Where("project_id = ? AND chain_transaction_id = ? AND role = ?",
			outboundDefaultProjectID, transaction.ID, models.ProjectTransactionSourceWithdrawal).
		Update("role", models.ProjectTransactionSourceManual).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("role mutation error = %v, want append-only rejection", err)
	}

	compatMirrored := newDetectedCountTransaction(fixture.BlockchainID, policyID, 1, required, "compat-mirror-"+uuid.NewString())
	if err := db.Omit(clause.Associations).Create(&compatMirrored).Error; err != nil {
		t.Fatalf("create compatibility-mirror transaction: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransaction{
		ProjectID: outboundDefaultProjectID, ChainTransactionID: compatMirrored.ID,
		BlockchainID: fixture.BlockchainID, Source: models.ProjectTransactionSourceSweep,
	}).Error; err != nil {
		t.Fatalf("insert compatibility row after v11: %v", err)
	}
	if err := db.First(&models.ProjectChainTransactionRole{},
		"project_id = ? AND chain_transaction_id = ? AND role = ?",
		outboundDefaultProjectID, compatMirrored.ID, models.ProjectTransactionSourceSweep,
	).Error; err != nil {
		t.Fatalf("load compatibility-mirrored role: %v", err)
	}

	roleMirrored := newDetectedCountTransaction(fixture.BlockchainID, policyID, 1, required, "role-mirror-"+uuid.NewString())
	if err := db.Omit(clause.Associations).Create(&roleMirrored).Error; err != nil {
		t.Fatalf("create role-mirror transaction: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ProjectID: outboundDefaultProjectID, ChainTransactionID: roleMirrored.ID,
		BlockchainID: fixture.BlockchainID, Role: models.ProjectTransactionSourceManual,
	}).Error; err != nil {
		t.Fatalf("insert role-first visibility: %v", err)
	}
	if err := db.First(&models.ProjectChainTransaction{},
		"project_id = ? AND chain_transaction_id = ? AND source = ?",
		outboundDefaultProjectID, roleMirrored.ID, models.ProjectTransactionSourceManual,
	).Error; err != nil {
		t.Fatalf("load role-mirrored compatibility row: %v", err)
	}

	if err := db.Model(&models.ChainTransaction{}).Where("id = ?", transaction.ID).
		Update("succeeded", true).Error; err != nil {
		t.Fatalf("enrich unknown receipt outcome: %v", err)
	}
	if err := db.Exec("UPDATE chain_transactions SET succeeded = NULL WHERE id = ?", transaction.ID).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("erase known receipt outcome error = %v, want immutable rejection", err)
	}
	if err := db.Model(&models.ChainTransaction{}).Where("id = ?", transaction.ID).
		Update("succeeded", false).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("contradict known receipt outcome error = %v, want immutable rejection", err)
	}
	var reloaded models.ChainTransaction
	if err := db.First(&reloaded, "id = ?", transaction.ID).Error; err != nil {
		t.Fatalf("reload receipt outcome: %v", err)
	}
	if reloaded.Succeeded == nil || !*reloaded.Succeeded {
		t.Fatalf("persisted receipt outcome = %#v, want true", reloaded.Succeeded)
	}
}

func TestEVMWithdrawalSettlementRequiresCanonicalPrincipalAndFeeEvidence(t *testing.T) {
	for _, test := range []struct {
		name               string
		principalAsset     func(outboundAssetFixture) uuid.UUID
		amount             string
		principalRawAtomic string
	}{
		{
			name:           "erc20",
			principalAsset: func(f outboundAssetFixture) uuid.UUID { return f.TokenAssetID },
			amount:         "25.123456", principalRawAtomic: "25123456",
		},
		{
			name:           "native",
			principalAsset: func(f outboundAssetFixture) uuid.UUID { return f.NativeAssetID },
			amount:         "0.25", principalRawAtomic: "250000000000000000",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedOutboundAssetFixture(t, db)
			scenario := seedOutboundSettlementScenario(
				t, db, fixture, test.principalAsset(fixture), test.amount, test.principalRawAtomic,
				"0.000021", "21000000000000", "0.001", true, true, true,
			)
			if err := settleOutboundScenario(db, scenario, true, true,
				scenario.nativeAccount, scenario.fixture.NativeAssetID, scenario.fee,
			); err != nil {
				t.Fatalf("settle exact principal and fee: %v", err)
			}
			var active int64
			if err := db.Model(&models.WithdrawalReservation{}).
				Where("withdrawal_id = ? AND status = 'active'", scenario.withdrawal.ID).
				Count(&active).Error; err != nil {
				t.Fatalf("count active holds: %v", err)
			}
			if active != 0 {
				t.Fatalf("active holds after settlement = %d, want 0", active)
			}
			var feeBalance ledger.ExactAmount
			if err := db.Raw(`
				SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
				FROM project_asset_postings WHERE project_asset_account_id = ?
			`, scenario.nativeAccount.ID).Row().Scan(&feeBalance); err != nil {
				t.Fatalf("read native balance after fee settlement: %v", err)
			}
			want, err := ledger.MustParseExactAmount("10").Sub(scenario.fee)
			if err != nil {
				t.Fatalf("subtract settled fee: %v", err)
			}
			if scenario.principalAccount.ID == scenario.nativeAccount.ID {
				want, err = want.Sub(scenario.withdrawal.Amount)
				if err != nil {
					t.Fatalf("subtract native principal: %v", err)
				}
			}
			if feeBalance.Cmp(want) != 0 {
				t.Fatalf("native balance = %s, want %s", feeBalance.String(), want.String())
			}
		})
	}

	tests := []struct {
		name             string
		fee              string
		feeRaw           string
		feeHold          string
		transferEvidence bool
		feeEvidence      bool
		postingFee       string
		wantError        string
	}{
		{name: "missing transfer effects", fee: "0.000021", feeRaw: "21000000000000", feeHold: "0.001", feeEvidence: true, postingFee: "0.000021", wantError: "paired transfer effects"},
		{name: "missing fee effect", fee: "0.000021", feeRaw: "21000000000000", feeHold: "0.001", transferEvidence: true, postingFee: "0.000021", wantError: "signer fee effect"},
		{name: "posting differs from receipt fee", fee: "0.000021", feeRaw: "21000000000000", feeHold: "0.001", transferEvidence: true, feeEvidence: true, postingFee: "0.00002", wantError: "must equal"},
		{name: "fee exceeds maximum hold", fee: "0.002", feeRaw: "2000000000000000", feeHold: "0.001", transferEvidence: true, feeEvidence: true, postingFee: "0.002", wantError: "held amount"},
		{name: "raw display mismatch", fee: "0.000021", feeRaw: "21000000000001", feeHold: "0.001", transferEvidence: true, feeEvidence: true, postingFee: "0.000021", wantError: "raw/display"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedOutboundAssetFixture(t, db)
			scenario := seedOutboundSettlementScenario(
				t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
				test.fee, test.feeRaw, test.feeHold, true, test.transferEvidence, test.feeEvidence,
			)
			postingFee := ledger.MustParseExactAmount(test.postingFee)
			err := settleOutboundScenario(db, scenario, true, true,
				scenario.nativeAccount, fixture.NativeAssetID, postingFee,
			)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("settlement error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestEVMFailedReceiptSettlesFeeOnly(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", false, false, true,
	)
	now := time.Now().UTC()
	if err := db.Model(&models.WithdrawalReservation{}).
		Where("id = ?", scenario.principalReservation.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "protocol_execution_failed",
		"released_by":         "evm-reconciler", "terminal_at": now, "updated_at": now,
	}).Error; err != nil {
		t.Fatalf("release failed-withdrawal principal hold: %v", err)
	}
	if err := settleOutboundScenario(db, scenario, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle failed receipt fee only: %v", err)
	}

	var feeCount, principalCount int64
	if err := db.Model(&models.ProjectAssetPosting{}).
		Where("withdrawal_id = ? AND role = 'network_fee'", scenario.withdrawal.ID).
		Count(&feeCount).Error; err != nil {
		t.Fatalf("count failed receipt fee postings: %v", err)
	}
	if err := db.Model(&models.ProjectAssetPosting{}).
		Where("withdrawal_id = ? AND role = 'principal'", scenario.withdrawal.ID).
		Count(&principalCount).Error; err != nil {
		t.Fatalf("count failed receipt principal postings: %v", err)
	}
	if feeCount != 1 || principalCount != 0 {
		t.Fatalf("failed receipt postings fee/principal = %d/%d, want 1/0", feeCount, principalCount)
	}
	var principalReservation, feeReservation models.WithdrawalReservation
	if err := db.First(&principalReservation, "id = ?", scenario.principalReservation.ID).Error; err != nil {
		t.Fatalf("reload released principal reservation: %v", err)
	}
	if err := db.First(&feeReservation, "id = ?", scenario.feeReservation.ID).Error; err != nil {
		t.Fatalf("reload consumed fee reservation: %v", err)
	}
	if principalReservation.Status != models.WithdrawalReservationStatusReleased ||
		feeReservation.Status != models.WithdrawalReservationStatusConsumed {
		t.Fatalf("failed receipt reservation statuses principal/fee = %s/%s, want released/consumed",
			principalReservation.Status, feeReservation.Status)
	}
	principalPosting := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount, models.ProjectAssetPostingRolePrincipal,
		scenario.withdrawal.Amount,
	)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Omit(clause.Associations).Create(&principalPosting).Error
	}); err == nil || !strings.Contains(err.Error(), "confirmed withdrawal") {
		t.Fatalf("failed receipt principal settlement error = %v, want rejection", err)
	}
}

func TestEVMFeeSettlementRejectsWrongAssetAccountProjectAndNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	nonNative := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount, models.ProjectAssetPostingRoleNetworkFee,
		scenario.fee,
	)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Omit(clause.Associations).Create(&nonNative).Error
	}); err == nil || !strings.Contains(err.Error(), "native asset") {
		t.Fatalf("non-native fee posting error = %v, want native-asset rejection", err)
	}

	for _, mutate := range []struct {
		name string
		fn   func(*models.ProjectAssetPosting)
	}{
		{name: "account", fn: func(p *models.ProjectAssetPosting) { p.ProjectAssetAccountID = scenario.principalAccount.ID }},
		{name: "project", fn: func(p *models.ProjectAssetPosting) { p.ProjectID = uuid.New() }},
		{name: "network", fn: func(p *models.ProjectAssetPosting) { p.BlockchainID = uuid.New() }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.nativeAccount, models.ProjectAssetPostingRoleNetworkFee,
				scenario.fee,
			)
			mutate.fn(&posting)
			if err := db.Omit(clause.Associations).Create(&posting).Error; err == nil {
				t.Fatalf("wrong %s fee posting unexpectedly succeeded", mutate.name)
			}
		})
	}
}

func TestOutboundBroadcastAttemptsRequireFreshDBTimeLease(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	const owner = "expired-signing-worker"
	now := time.Now().UTC()
	createdAt := now.Add(-time.Hour)
	nextAttemptAt := createdAt.Add(time.Minute)
	amount := ledger.MustParseExactAmount("1")
	withdrawal := models.Withdrawal{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.TokenAssetID,
		AllowlistRevision: 1, Source: "treasury", Amount: amount, RawAmount: amount.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886e0f7030069857d2e4169ee7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &nextAttemptAt, RequestedBy: "expired-lease-test",
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create old queued withdrawal: %v", err)
	}
	leaseAcquiredAt := now.Add(-20 * time.Minute)
	leaseExpiresAt := now.Add(2 * time.Second)
	if err := db.Table("withdrawals").Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status": models.WithdrawalStatusSigning, "attempt_count": 1,
		"next_attempt_at": nil, "last_attempt_at": leaseAcquiredAt,
		"lease_owner": owner, "lease_acquired_at": leaseAcquiredAt,
		"lease_expires_at": leaseExpiresAt, "lease_fencing_token": 1,
		"updated_at": now,
	}).Error; err != nil {
		t.Fatalf("claim withdrawal with short live lease: %v", err)
	}

	nonceState := models.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		Address:              outboundSettlementSigner,
		NextNonce:            ledger.MustParseExactAmount("7"),
		ObservedPendingNonce: ledger.MustParseExactAmount("7"),
		ObservedAt:           now, Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := db.Omit(clause.Associations).Create(&nonceState).Error; err != nil {
		t.Fatalf("create expired-lease nonce state: %v", err)
	}
	allocation := models.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID,
		BlockchainID: fixture.BlockchainID, Address: nonceState.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: ledger.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: 1, AllocatedBy: owner,
		Status:   models.EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := db.Omit(clause.Associations).Create(&allocation).Error; err != nil {
		t.Fatalf("persist allocation under expired pre-broadcast lease: %v", err)
	}
	signedBytes := []byte{0x02, 0x01, 0x07}
	digest := sha256.Sum256(signedBytes)
	intent := models.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.TokenAssetID, SigningGeneration: 1,
		WithdrawalFencingToken: 1, Protocol: models.OutboundProtocolEVM,
		ProtocolIdentity:       datatypes.JSON([]byte(`{"nonce":"7","from_address":"` + outboundSettlementSigner + `"}`)),
		EVMNonceAllocationID:   &allocation.ID,
		TxHash:                 "0x" + strings.Repeat("d", 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		Serializer: "eip-1559-rlp-v1", SignerKeyReference: "kms://test/expired",
		SignerKeyVersion: "1", SignedBy: owner, SignedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&intent).Error; err != nil {
		t.Fatalf("persist signed evidence before lease expiry: %v", err)
	}
	if err := db.Exec("SELECT pg_sleep(2.1)").Error; err != nil {
		t.Fatalf("cross pre-broadcast lease boundary: %v", err)
	}

	initialAttempt := models.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(), WithdrawalFencingToken: 1,
		Provider: "evm-json-rpc", WorkerID: owner,
		Status:      models.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{}`)), StartedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&initialAttempt).Error; err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired signing lease attempt error = %v, want DB-time rejection", err)
	}

	reconciliation := models.OutboundReconciliationCase{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID: fixture.BlockchainID, WithdrawalID: withdrawal.ID,
		SignedTransactionIntentID: intent.ID, Generation: 1,
		ReasonCode: "expired_lease_test", Status: models.OutboundReconciliationStatusPending,
		MaxAttempts: 20, NextAttemptAt: &nextAttemptAt,
		SafeContext: datatypes.JSON([]byte(`{}`)), CreatedBy: owner,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&reconciliation).Error; err != nil {
		t.Fatalf("create expired-lease reconciliation case: %v", err)
	}
	if err := db.Table("outbound_reconciliation_cases").Where("id = ?", reconciliation.ID).Updates(map[string]any{
		"status":        models.OutboundReconciliationStatusRunning,
		"attempt_count": 1, "next_attempt_at": nil, "last_attempt_at": leaseAcquiredAt,
		"lease_owner": "expired-reconciler", "lease_acquired_at": leaseAcquiredAt,
		"lease_expires_at": leaseExpiresAt, "lease_fencing_token": 1,
		"updated_at": now,
	}).Error; err != nil {
		t.Fatalf("claim reconciliation with already expired but schema-valid lease: %v", err)
	}
	reconciliationFence := int64(1)
	reconciliationAttempt := initialAttempt
	reconciliationAttempt.ID = uuid.New()
	reconciliationAttempt.AttemptToken = uuid.New()
	reconciliationAttempt.WorkerID = "expired-reconciler"
	reconciliationAttempt.ReconciliationCaseID = &reconciliation.ID
	reconciliationAttempt.ReconciliationFencingToken = &reconciliationFence
	if err := db.Omit(clause.Associations).Create(&reconciliationAttempt).Error; err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired reconciliation lease attempt error = %v, want DB-time rejection", err)
	}
}

func assertMigration11Shape(t *testing.T, db *gorm.DB, want bool) {
	t.Helper()
	var roles, nonceIndex bool
	if err := db.Raw("SELECT to_regclass('public.project_chain_transaction_roles') IS NOT NULL").Scan(&roles).Error; err != nil {
		t.Fatalf("inspect role projection: %v", err)
	}
	if err := db.Raw("SELECT to_regclass('public.uq_evm_nonce_allocations_one_nonterminal_per_state') IS NOT NULL").Scan(&nonceIndex).Error; err != nil {
		t.Fatalf("inspect one-in-flight nonce index: %v", err)
	}
	var columnCount int64
	if err := db.Raw(`
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND (
			(table_name = 'chain_transactions' AND column_name = 'succeeded') OR
			(table_name = 'outbound_broadcast_attempts' AND column_name IN (
				'reconciliation_case_id', 'reconciliation_fencing_token'
			))
		)
	`).Scan(&columnCount).Error; err != nil {
		t.Fatalf("inspect migration 11 columns: %v", err)
	}
	if roles != want || nonceIndex != want || (columnCount == 3) != want {
		t.Fatalf("migration 11 shape roles=%v nonce_index=%v columns=%d want_present=%v", roles, nonceIndex, columnCount, want)
	}
}

func seedOutboundSettlementScenario(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	principalAssetID uuid.UUID,
	principalAmount, principalRawAtomic, feeAmount, feeRawAtomic, feeHold string,
	succeeded, includeTransfer, includeFee bool,
) outboundSettlementScenario {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "outbound-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: outboundSettlementSigner,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "outbound-test", ChangeReason: "settlement fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create outbound signer binding: %v", err)
	}

	nativeAccount := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	creditOutboundAccount(t, db, nativeAccount, ledger.MustParseExactAmount("10"))
	principalAccount := nativeAccount
	if principalAssetID != fixture.NativeAssetID {
		principalAccount = createOutboundAccount(t, db, fixture, principalAssetID)
		creditOutboundAccount(t, db, principalAccount, ledger.MustParseExactAmount("100"))
	}
	withdrawal := createOutboundWithdrawal(t, db, fixture, principalAssetID, principalAmount)
	const owner = "evm-outbound-worker"
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	principalReservation := newOutboundReservation(
		principalAccount, withdrawal, models.WithdrawalReservationPurposePrincipal,
		principalAmount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principalReservation).Error; err != nil {
		t.Fatalf("create principal settlement reservation: %v", err)
	}
	feeReservation := newOutboundReservation(
		nativeAccount, withdrawal, models.WithdrawalReservationPurposeNetworkFee,
		feeHold, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&feeReservation).Error; err != nil {
		t.Fatalf("create maximum fee reservation: %v", err)
	}

	transaction, block := createConfirmedOutboundTransaction(
		t, db, fixture.BlockchainID, feeAmount, feeRawAtomic, succeeded,
	)
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ProjectID: outboundDefaultProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.BlockchainID, Role: models.ProjectTransactionSourceWithdrawal,
	}).Error; err != nil {
		t.Fatalf("create withdrawal transaction role: %v", err)
	}
	scenario := outboundSettlementScenario{
		fixture: fixture, principalAccount: principalAccount, nativeAccount: nativeAccount,
		withdrawal: withdrawal, principalReservation: principalReservation,
		feeReservation: feeReservation, transaction: transaction, block: block,
		principalRawAtomic: principalRawAtomic,
		fee:                ledger.MustParseExactAmount(feeAmount), feeRawAtomic: feeRawAtomic,
	}
	insertOutboundCanonicalEvidence(t, db, scenario, includeTransfer, includeFee)
	if err := finishOutboundWithdrawal(db, withdrawal.ID, transaction, succeeded); err != nil {
		t.Fatalf("finish outbound withdrawal from receipt: %v", err)
	}
	return scenario
}

func createConfirmedOutboundTransaction(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	feeAmount, rawFee string,
	succeeded bool,
) (models.ChainTransaction, models.ChainBlock) {
	t.Helper()
	now := time.Now().UTC()
	policyID := uuid.New()
	required := int64(1)
	createConfirmationPolicy(t, db, policyID, blockchainID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	position := int64(100)
	blockHash := "0x" + strings.Repeat("b", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &blockHash, Status: models.ChainBlockStatusCanonical,
		Finality: models.ChainFinalityConfirmed, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("create settlement inclusion block: %v", err)
	}
	fee := ledger.MustParseExactAmount(feeAmount)
	remaining := int64(0)
	progress := int16(100)
	mainAddress := outboundSettlementSigner
	destination := "0x52908400098527886e0f7030069857d2e4169ee7"
	txHash := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", "")
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: blockchainID, TxHash: txHash,
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: &blockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: policyID, EffectivePolicyVersion: 1,
		ConfirmationMode:          models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required, CurrentConfirmationCount: &required,
		RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
		RequiredPosition: &position, ProcessedPosition: &position,
		ConfirmationCalculatedAt: now, ScannerStale: false,
		Fee: &fee, RawFee: &rawFee, SenderAddress: &mainAddress, RecipientAddress: &destination,
		ConfirmedAt: &now, Metadata: datatypes.JSON([]byte(`{"source":"receipt"}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create confirmed outbound transaction: %v", err)
	}
	return transaction, block
}

func insertOutboundCanonicalEvidence(
	t *testing.T,
	db *gorm.DB,
	scenario outboundSettlementScenario,
	includeTransfer, includeFee bool,
) {
	t.Helper()
	now := time.Now().UTC()
	if includeTransfer {
		kind := "evm_erc20_transfer"
		if scenario.withdrawal.ChainAssetID == scenario.fixture.NativeAssetID {
			kind = "evm_native_transfer"
		}
		event := models.ChainEvent{
			ID: uuid.New(), BlockchainID: scenario.fixture.BlockchainID,
			ChainTransactionID: &scenario.transaction.ID, BlockID: &scenario.block.ID,
			BlockPosition: &scenario.block.Position, BlockHash: scenario.block.BlockHash,
			EventKey: "evm:" + scenario.transaction.TxHash + ":transfer",
			TxID:     scenario.transaction.TxHash, EventKind: kind,
			Source: models.ChainEventSourceNode, Status: models.ChainEventStatusCanonical,
			Finality: models.ChainFinalityConfirmed, AllowlistRevision: 1,
			EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
			t.Fatalf("create canonical transfer event: %v", err)
		}
		effects := []models.ChainEffect{
			{
				ID: uuid.New(), BlockchainID: scenario.fixture.BlockchainID, EventID: event.ID,
				EffectKey: "from:" + outboundSettlementSigner, EffectIndex: 0,
				ChainAssetID: scenario.withdrawal.ChainAssetID, Address: outboundSettlementSigner,
				Amount: scenario.withdrawal.Amount.Neg(), RawAmount: "-" + scenario.principalRawAtomic,
				Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
			},
			{
				ID: uuid.New(), BlockchainID: scenario.fixture.BlockchainID, EventID: event.ID,
				EffectKey: "to:" + strings.ToLower(scenario.withdrawal.DestinationAddress), EffectIndex: 1,
				ChainAssetID: scenario.withdrawal.ChainAssetID, Address: strings.ToLower(scenario.withdrawal.DestinationAddress),
				Amount: scenario.withdrawal.Amount, RawAmount: scenario.principalRawAtomic,
				Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
			},
		}
		if err := db.Omit(clause.Associations).Create(&effects).Error; err != nil {
			t.Fatalf("create canonical transfer effects: %v", err)
		}
	}
	if includeFee {
		event := models.ChainEvent{
			ID: uuid.New(), BlockchainID: scenario.fixture.BlockchainID,
			ChainTransactionID: &scenario.transaction.ID, BlockID: &scenario.block.ID,
			BlockPosition: &scenario.block.Position, BlockHash: scenario.block.BlockHash,
			EventKey: "evm:" + scenario.transaction.TxHash + ":fee",
			TxID:     scenario.transaction.TxHash, EventKind: "evm_transaction_fee",
			Source: models.ChainEventSourceNode, Status: models.ChainEventStatusCanonical,
			Finality: models.ChainFinalityConfirmed, AllowlistRevision: 1,
			EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
			t.Fatalf("create canonical fee event: %v", err)
		}
		effect := models.ChainEffect{
			ID: uuid.New(), BlockchainID: scenario.fixture.BlockchainID, EventID: event.ID,
			EffectKey: "payer:" + outboundSettlementSigner, EffectIndex: 0,
			ChainAssetID: scenario.fixture.NativeAssetID, Address: outboundSettlementSigner,
			Amount: scenario.fee.Neg(), RawAmount: "-" + scenario.feeRawAtomic,
			Kind: models.ChainEffectKindFee, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		}
		if err := db.Omit(clause.Associations).Create(&effect).Error; err != nil {
			t.Fatalf("create canonical fee effect: %v", err)
		}
	}
}

func finishOutboundWithdrawal(
	db *gorm.DB,
	withdrawalID uuid.UUID,
	transaction models.ChainTransaction,
	succeeded bool,
) error {
	return db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if err := tx.Table("withdrawals").Where("id = ?", withdrawalID).Updates(map[string]any{
			"status":               models.WithdrawalStatusBroadcast,
			"chain_transaction_id": transaction.ID, "tx_hash": transaction.TxHash,
			"broadcast_at": now, "lease_owner": nil, "lease_acquired_at": nil,
			"lease_expires_at": nil, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		updates := map[string]any{
			"completed_at": now, "updated_at": now,
		}
		if succeeded {
			updates["status"] = models.WithdrawalStatusConfirmed
		} else {
			updates["status"] = models.WithdrawalStatusFailed
			updates["failure_code"] = "protocol_execution_failed"
			updates["failure_message"] = "transaction execution reverted"
			updates["failure_retryable"] = false
		}
		return tx.Table("withdrawals").Where("id = ?", withdrawalID).Updates(updates).Error
	})
}

func settleOutboundScenario(
	db *gorm.DB,
	scenario outboundSettlementScenario,
	settlePrincipal, settleFee bool,
	feeAccount models.ProjectAssetAccount,
	feeAssetID uuid.UUID,
	feeAmount ledger.ExactAmount,
) error {
	return db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if settlePrincipal {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.principalAccount,
				models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
			)
			if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
				return err
			}
			if err := tx.Model(&models.WithdrawalReservation{}).
				Where("id = ?", scenario.principalReservation.ID).Updates(map[string]any{
				"status":                models.WithdrawalReservationStatusConsumed,
				"settlement_posting_id": posting.ID, "terminal_at": now, "updated_at": now,
			}).Error; err != nil {
				return err
			}
		}
		if settleFee {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, feeAccount,
				models.ProjectAssetPostingRoleNetworkFee, feeAmount,
			)
			posting.ChainAssetID = feeAssetID
			if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
				return err
			}
			if err := tx.Model(&models.WithdrawalReservation{}).
				Where("id = ?", scenario.feeReservation.ID).Updates(map[string]any{
				"status":                models.WithdrawalReservationStatusConsumed,
				"settlement_posting_id": posting.ID, "terminal_at": now, "updated_at": now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func newOutboundSettlementPosting(
	withdrawal models.Withdrawal,
	account models.ProjectAssetAccount,
	role models.ProjectAssetPostingRole,
	amount ledger.ExactAmount,
) models.ProjectAssetPosting {
	return models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		ProjectID: account.ProjectID, BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionDebit,
		Amount:       amount, RawAmount: amount.String(), Role: role,
		SourceType:   models.ProjectAssetPostingSourceWithdrawalSettlement,
		WithdrawalID: &withdrawal.ID, CreatedBy: "evm-settlement-worker",
		EffectiveAt: time.Now().UTC(),
	}
}
