package schemarules

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type outboundSettlementScenario struct {
	fixture              testutil.OutboundAssetFixture
	principalAccount     models.LedgerAccount
	nativeAccount        models.LedgerAccount
	withdrawal           models.Withdrawal
	principalReservation testutil.WithdrawalReservation
	feeReservation       testutil.WithdrawalReservation
	transaction          models.ChainTransaction
	block                models.ChainBlock
	principalRawAtomic   string
	fee                  ledger.ExactAmount
	succeeded            bool
}

func TestOneChainTransactionCarriesBothLedgerRoles(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	fixture := testutil.SeedOutboundAssetFixture(t, db)
	policyID := uuid.New()
	required := int64(1)
	testutil.CreateConfirmationPolicy(t, db, policyID, fixture.BlockchainID, 1,
		&required)
	transaction := testutil.NewDetectedCountTransaction(
		fixture.BlockchainID, policyID, 1, required, "role-mirror-"+uuid.NewString())
	if err := db.Omit(
		clause.Associations, "Succeeded", "CanonicalityGeneration",
	).Create(&transaction).Error; err != nil {
		t.Fatalf("create chain transaction: %v", err)
	}
	depositRole := models.LedgerChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.BlockchainID, Role: models.LedgerTransactionSourceDeposit,
	}
	if err := db.Omit(clause.Associations).Create(&depositRole).Error; err != nil {
		t.Fatalf("create the deposit role: %v", err)
	}

	withdrawalRole := models.LedgerChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.BlockchainID, Role: models.LedgerTransactionSourceWithdrawal,
	}
	if err := db.Omit(clause.Associations).Create(&withdrawalRole).Error; err != nil {
		t.Fatalf("append second role: %v", err)
	}
	var roleCount int64
	if err := db.Model(&models.LedgerChainTransactionRole{}).
		Where("chain_transaction_id = ?", transaction.ID).
		Count(&roleCount).Error; err != nil {
		t.Fatalf("count coexisting transaction roles: %v", err)
	}
	if roleCount != 2 {
		t.Fatalf("transaction role count = %d, want 2", roleCount)
	}
	if err := db.Model(&models.LedgerChainTransactionRole{}).
		Where("chain_transaction_id = ? AND role = ?",
			transaction.ID, models.LedgerTransactionSourceWithdrawal).
		Update("role", models.LedgerTransactionSourceSweep).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("role mutation error = %v, want append-only rejection", err)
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
	t.Parallel()
	for _, test := range []struct {
		name               string
		principalAsset     func(testutil.OutboundAssetFixture) uuid.UUID
		amount             string
		principalRawAtomic string
	}{
		{
			name:           "erc20",
			principalAsset: func(f testutil.OutboundAssetFixture) uuid.UUID { return f.TokenAssetID },
			amount:         "25.123456", principalRawAtomic: "25123456",
		},
		{
			name:           "native",
			principalAsset: func(f testutil.OutboundAssetFixture) uuid.UUID { return f.NativeAssetID },
			amount:         "0.25", principalRawAtomic: "250000000000000000",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedOutboundAssetFixture(t, db)
			scenario := seedOutboundSettlementScenario(
				t, db, fixture, test.principalAsset(fixture), test.amount, test.principalRawAtomic,
				"0.000021", "21000000000000", "0.001", true, true,
			)
			if err := settleOutboundScenario(db, scenario, true, true,
				scenario.nativeAccount, scenario.fixture.NativeAssetID, scenario.fee,
			); err != nil {
				t.Fatalf("settle exact principal and fee: %v", err)
			}
			var active int64
			if err := db.Model(&testutil.WithdrawalReservation{}).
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
				FROM ledger_postings WHERE ledger_account_id = ?
			`, scenario.nativeAccount.ID).Row().Scan(&feeBalance); err != nil {
				t.Fatalf("read native balance after fee settlement: %v", err)
			}
			want, err := testutil.MustParseExactAmount("10").Sub(scenario.fee)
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

	for _, test := range []struct {
		name      string
		spoil     func(t *testing.T, db *gorm.DB, scenario *outboundSettlementScenario)
		wantError string
	}{
		{"missing transfer effects", func(t *testing.T, db *gorm.DB, scenario *outboundSettlementScenario) {
			testutil.MustExec(t, db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`,
				scenario.transaction.ID)
		}, "paired transfer effects"},
		{"principal one unit over", func(_ *testing.T, _ *gorm.DB, scenario *outboundSettlementScenario) {
			scenario.withdrawal.Amount = testutil.MustParseExactAmount("25.123457")
		}, "withdrawal asset and amount exactly"},
		{"principal of a standard no EVM chain has", func(t *testing.T, db *gorm.DB, scenario *outboundSettlementScenario) {
			testutil.WithTriggersDisabled(t, db, "chain_assets", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_assets SET standard = 'tron_trc20' WHERE id = ?`,
					scenario.fixture.TokenAssetID)
			})
		}, "bound-signer transaction"},
		{"posting differs from receipt fee", func(_ *testing.T, _ *gorm.DB, scenario *outboundSettlementScenario) {
			scenario.fee = testutil.MustParseExactAmount("0.000020999999999999")
		}, "must equal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedOutboundAssetFixture(t, db)
			scenario := seedOutboundSettlementScenario(
				t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
				"0.000021", "21000000000000", "0.001", true, true,
			)
			test.spoil(t, db, &scenario)
			err := settleOutboundScenario(db, scenario, true, true,
				scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
			)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("settlement error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestEVMFailedReceiptSettlesFeeOnly(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", false, false,
	)
	now := time.Now().UTC()
	if err := db.Model(&testutil.WithdrawalReservation{}).
		Where("id = ?", scenario.principalReservation.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "protocol_execution_failed",
		"released_by":         "evm-reconciler", "terminal_at": now, "updated_at": now,
	}).Error; err != nil {
		t.Fatalf("release failed-withdrawal principal hold: %v", err)
	}
	testutil.RequireRefusal(t, db.Transaction(func(tx *gorm.DB) error {
		if err := insertPosting(tx, newOutboundSettlementPosting(scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleNetworkFee, scenario.fee)); err != nil {
			return err
		}
		return tx.Exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'attempts_exhausted',
			failure_message = 'test', completed_at = now(), updated_at = now() WHERE id = ?`, scenario.withdrawal.ID).Error
	}), "23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
		"charge a fee to a payout that failed off the chain")
	if err := settleOutboundScenario(db, scenario, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle failed receipt fee only: %v", err)
	}

	var feeCount, principalCount int64
	if err := db.Model(&models.LedgerPosting{}).
		Where("withdrawal_id = ? AND role = 'network_fee'", scenario.withdrawal.ID).
		Count(&feeCount).Error; err != nil {
		t.Fatalf("count failed receipt fee postings: %v", err)
	}
	if err := db.Model(&models.LedgerPosting{}).
		Where("withdrawal_id = ? AND role = 'principal'", scenario.withdrawal.ID).
		Count(&principalCount).Error; err != nil {
		t.Fatalf("count failed receipt principal postings: %v", err)
	}
	if feeCount != 1 || principalCount != 0 {
		t.Fatalf("failed receipt postings fee/principal = %d/%d, want 1/0", feeCount, principalCount)
	}
	var principalReservation, feeReservation testutil.WithdrawalReservation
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
		scenario.withdrawal, scenario.principalAccount, models.LedgerPostingRolePrincipal,
		scenario.withdrawal.Amount,
	)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Omit(clause.Associations).Create(&principalPosting).Error
	}); err == nil || !strings.Contains(err.Error(), "confirmed withdrawal") {
		t.Fatalf("failed receipt principal settlement error = %v, want rejection", err)
	}
}

func TestEVMFeeSettlementRejectsWrongAssetAccountAndNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true,
	)

	nonNative := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount, models.LedgerPostingRoleNetworkFee,
		scenario.fee,
	)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Omit(clause.Associations).Create(&nonNative).Error
	}); err == nil || !strings.Contains(err.Error(), "native asset") {
		t.Fatalf("non-native fee posting error = %v, want native-asset rejection", err)
	}
	testutil.RequireRefusal(t, insertSettlementPosting(db, scenario, newOutboundSettlementPosting(
		scenario.withdrawal, scenario.nativeAccount, models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)), "23514", "withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly",
		"settle a token principal in the native asset")

	for _, mutate := range []struct {
		name string
		fn   func(*models.LedgerPosting)
	}{
		{name: "account", fn: func(p *models.LedgerPosting) { p.LedgerAccountID = scenario.principalAccount.ID }},
		{name: "network", fn: func(p *models.LedgerPosting) { p.BlockchainID = uuid.New() }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.nativeAccount, models.LedgerPostingRoleNetworkFee,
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
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "expired-signing-worker"
	var now time.Time
	if err := db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	now = now.UTC()
	createdAt := now.Add(-time.Hour)
	nextAttemptAt := createdAt.Add(time.Minute)
	amount := testutil.MustParseExactAmount("1")
	withdrawal := models.Withdrawal{
		ExternalID:   testutil.NewExternalID(),
		ID:           uuid.New(),
		BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.TokenAssetID,
		Amount:             amount,
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886e0f7030069857d2e4169ee7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &nextAttemptAt, RequestedBy: "expired-lease-test",
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create old queued withdrawal: %v", err)
	}

	nonceState := testutil.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		Address:   testutil.OutboundSettlementSigner,
		NextNonce: testutil.MustParseExactAmount("7"),
	}
	allocation := testutil.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID,
		BlockchainID: fixture.BlockchainID, Address: nonceState.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: testutil.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: 1, AllocatedBy: owner,
		Status: testutil.EVMNonceAllocationStatusAllocated,
	}
	signedBytes := []byte{0x02, 0x01, 0x07}
	digest := sha256.Sum256(signedBytes)
	intent := testutil.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.TokenAssetID, SigningGeneration: 1,
		WithdrawalFencingToken: 1, Protocol: testutil.OutboundProtocolEVM,
		ProtocolIdentity:       datatypes.JSON([]byte(`{"nonce":"7","from_address":"` + testutil.OutboundSettlementSigner + `"}`)),
		EVMNonceAllocationID:   &allocation.ID,
		TxHash:                 "0x" + strings.Repeat("d", 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		SignerKeyReference: "kms://test/expired",
		SignedBy:           owner, SignedAt: now,
	}
	// The evidence needs a live lease, so it commits with the claim or not at all: a seed slower than its lease
	// rolls back and runs again under a longer one. The database stamps the lease; nothing backdates it.
	var seedErr error
	for lease := 2 * time.Second; lease <= time.Minute; lease *= 2 {
		seedErr = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`
				UPDATE withdrawals
				   SET status = 'signing', attempt_count = 1, next_attempt_at = NULL,
				       last_attempt_at = clock_timestamp() - interval '20 minutes',
				       lease_owner = ?, lease_acquired_at = clock_timestamp() - interval '20 minutes',
				       lease_expires_at = clock_timestamp() + make_interval(secs => ?),
				       lease_fencing_token = 1, updated_at = clock_timestamp()
				 WHERE id = ?`, owner, lease.Seconds(), withdrawal.ID).Error; err != nil {
				return err
			}
			for _, row := range []any{&nonceState, &allocation, &intent} {
				if err := tx.Omit(clause.Associations).Create(row).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if seedErr == nil || !strings.Contains(seedErr.Error(), "stale, expired, or non-signing worker") {
			break
		}
	}
	if seedErr != nil {
		t.Fatalf("claim and persist signed evidence under a live lease: %v", seedErr)
	}
	var lease struct {
		AcquiredAt time.Time `gorm:"column:lease_acquired_at"`
		ExpiresAt  time.Time `gorm:"column:lease_expires_at"`
	}
	if err := db.Raw(`SELECT lease_acquired_at, lease_expires_at FROM withdrawals WHERE id = ?`,
		withdrawal.ID).Scan(&lease).Error; err != nil {
		t.Fatalf("read the signing lease: %v", err)
	}
	// Waits out the lease itself: the schema refuses shortening one.
	if err := db.Exec(`
		SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0)::double precision)
		  FROM withdrawals WHERE id = ?`, withdrawal.ID).Error; err != nil {
		t.Fatalf("cross pre-broadcast lease boundary: %v", err)
	}

	initialAttempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(), WithdrawalFencingToken: 1,
		Provider: "evm-json-rpc", WorkerID: owner,
		Status:      testutil.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{}`)), StartedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&initialAttempt).Error; err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired signing lease attempt error = %v, want DB-time rejection", err)
	}

	reconciliation := testutil.OutboundReconciliationCase{
		ID:           uuid.New(),
		BlockchainID: fixture.BlockchainID, WithdrawalID: withdrawal.ID,
		SignedTransactionIntentID: intent.ID, Generation: 1,
		ReasonCode: "expired_lease_test", Status: testutil.OutboundReconciliationStatusPending,
		MaxAttempts: 20, NextAttemptAt: &nextAttemptAt,
		SafeContext: datatypes.JSON([]byte(`{}`)), CreatedBy: owner,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&reconciliation).Error; err != nil {
		t.Fatalf("create expired-lease reconciliation case: %v", err)
	}
	if err := db.Table("outbound_reconciliation_cases").Where("id = ?", reconciliation.ID).Updates(map[string]any{
		"status":        testutil.OutboundReconciliationStatusRunning,
		"attempt_count": 1, "next_attempt_at": nil, "last_attempt_at": lease.AcquiredAt,
		"lease_owner": "expired-reconciler", "lease_acquired_at": lease.AcquiredAt,
		"lease_expires_at": lease.ExpiresAt, "lease_fencing_token": 1,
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

// A payout broadcast on its confirmed transaction, both holds active: settleOutboundScenario ends it.
func seedOutboundSettlementScenario(
	t *testing.T,
	db *gorm.DB,
	fixture testutil.OutboundAssetFixture,
	principalAssetID uuid.UUID,
	principalAmount, principalRawAtomic, feeAmount, feeRawAtomic, feeHold string,
	succeeded, includeTransfer bool,
) outboundSettlementScenario {
	t.Helper()
	scenario := seedSettlementWithoutTransactionRole(t, db, fixture, principalAssetID, principalAmount,
		principalRawAtomic, feeAmount, feeRawAtomic, feeHold, succeeded, includeTransfer)
	linkWithdrawalTransactionRole(t, db, scenario)
	return scenario
}

func linkWithdrawalTransactionRole(t *testing.T, db *gorm.DB, scenario outboundSettlementScenario) {
	t.Helper()
	if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: scenario.transaction.ID,
		BlockchainID:       scenario.fixture.BlockchainID, Role: models.LedgerTransactionSourceWithdrawal,
	}).Error; err != nil {
		t.Fatalf("create withdrawal transaction role: %v", err)
	}
}

func seedSettlementWithoutTransactionRole(
	t *testing.T,
	db *gorm.DB,
	fixture testutil.OutboundAssetFixture,
	principalAssetID uuid.UUID,
	principalAmount, principalRawAtomic, feeAmount, feeRawAtomic, feeHold string,
	succeeded, includeTransfer bool,
) outboundSettlementScenario {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "outbound-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: testutil.OutboundSettlementSigner,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "outbound-test", ChangeReason: "settlement fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create outbound signer binding: %v", err)
	}

	nativeAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	testutil.CreditOutboundAccount(t, db, nativeAccount, testutil.MustParseExactAmount("10"))
	principalAccount := nativeAccount
	if principalAssetID != fixture.NativeAssetID {
		principalAccount = testutil.CreateOutboundAccount(t, db, fixture, principalAssetID)
		testutil.CreditOutboundAccount(t, db, principalAccount, testutil.MustParseExactAmount("100"))
	}
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, principalAssetID, principalAmount)
	const owner = "evm-outbound-worker"
	fence := testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	principalReservation := testutil.NewOutboundReservation(
		principalAccount, withdrawal, models.WithdrawalReservationPurposePrincipal,
		principalAmount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principalReservation).Error; err != nil {
		t.Fatalf("create principal settlement reservation: %v", err)
	}
	feeReservation := testutil.NewOutboundReservation(
		nativeAccount, withdrawal, models.WithdrawalReservationPurposeNetworkFee,
		feeHold, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&feeReservation).Error; err != nil {
		t.Fatalf("create maximum fee reservation: %v", err)
	}

	transaction, block := createConfirmedOutboundTransaction(
		t, db, fixture.BlockchainID, feeAmount, feeRawAtomic, succeeded,
	)
	scenario := outboundSettlementScenario{
		fixture: fixture, principalAccount: principalAccount, nativeAccount: nativeAccount,
		withdrawal: withdrawal, principalReservation: principalReservation,
		feeReservation: feeReservation, transaction: transaction, block: block,
		principalRawAtomic: principalRawAtomic,
		fee:                testutil.MustParseExactAmount(feeAmount), succeeded: succeeded,
	}
	if includeTransfer {
		insertOutboundTransferEvidence(t, db, scenario)
	}
	// A fresh stamp, not `now` above: a payout is broadcast after it was created.
	broadcastAt := time.Now().UTC()
	if err := db.Table("withdrawals").Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status": models.WithdrawalStatusBroadcast, "chain_transaction_id": transaction.ID,
		"tx_hash": transaction.TxHash, "broadcast_at": broadcastAt, "lease_owner": nil,
		"lease_acquired_at": nil, "lease_expires_at": nil, "updated_at": broadcastAt,
	}).Error; err != nil {
		t.Fatalf("link the broadcast transaction: %v", err)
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
	testutil.CreateConfirmationPolicy(t, db, policyID, blockchainID, 1, &required)
	position := int64(100)
	blockHash := "0x" + strings.Repeat("b", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &blockHash, Status: models.ChainBlockStatusCanonical,
		Metadata:  datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
		ParentHash: new("fixture-parent"), BlockTime: new(time.Now().UTC()),
	}
	if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("create settlement inclusion block: %v", err)
	}
	fee := testutil.MustParseExactAmount(feeAmount)
	remaining := int64(0)
	progress := int16(100)
	mainAddress := testutil.OutboundSettlementSigner
	destination := "0x52908400098527886e0f7030069857d2e4169ee7"
	txHash := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", "")
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: blockchainID, TxHash: txHash,
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: &blockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: policyID, EffectivePolicyVersion: 1,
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

func insertOutboundTransferEvidence(t *testing.T, db *gorm.DB, scenario outboundSettlementScenario) {
	t.Helper()
	now := time.Now().UTC()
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
			EffectKey: "from:" + testutil.OutboundSettlementSigner, EffectIndex: 0,
			ChainAssetID: scenario.withdrawal.ChainAssetID, Address: testutil.OutboundSettlementSigner,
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

// Ends the payout as confirmed, or failed on chain.
func finishOutboundWithdrawal(db *gorm.DB, scenario outboundSettlementScenario, confirmed bool) error {
	now := time.Now().UTC()
	updates := map[string]any{"status": models.WithdrawalStatusConfirmed, "completed_at": now, "updated_at": now}
	if !confirmed {
		updates["status"] = models.WithdrawalStatusFailed
		updates["failure_code"] = "protocol_execution_failed"
		updates["failure_message"] = "transaction execution reverted"
	}
	return db.Table("withdrawals").Where("id = ?", scenario.withdrawal.ID).Updates(updates).Error
}

// The posting alone in the transaction that ends its payout: the posting's deferred check answers first.
func insertSettlementPosting(db *gorm.DB, scenario outboundSettlementScenario, posting models.LedgerPosting) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := insertPosting(tx, posting); err != nil {
			return err
		}
		return finishOutboundWithdrawal(tx, scenario, scenario.succeeded)
	})
}

// Posts, consumes and ends the payout in one transaction, in the order of outbound.SettleHolds.
func settleOutboundScenario(
	db *gorm.DB,
	scenario outboundSettlementScenario,
	settlePrincipal, settleFee bool,
	feeAccount models.LedgerAccount,
	feeAssetID uuid.UUID,
	feeAmount ledger.ExactAmount,
) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if settlePrincipal {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.principalAccount,
				models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
			)
			if err := insertPosting(tx, posting); err != nil {
				return err
			}
			if err := consumeOutboundHold(tx, scenario.principalReservation.ID, posting.ID); err != nil {
				return err
			}
		}
		if settleFee {
			posting := newOutboundSettlementPosting(
				scenario.withdrawal, feeAccount,
				models.LedgerPostingRoleNetworkFee, feeAmount,
			)
			posting.ChainAssetID = feeAssetID
			if err := insertPosting(tx, posting); err != nil {
				return err
			}
			if err := consumeOutboundHold(tx, scenario.feeReservation.ID, posting.ID); err != nil {
				return err
			}
		}
		return finishOutboundWithdrawal(tx, scenario, scenario.succeeded)
	})
}

func consumeOutboundHold(db *gorm.DB, holdID, postingID uuid.UUID) error {
	now := time.Now().UTC()
	return db.Model(&testutil.WithdrawalReservation{}).Where("id = ?", holdID).Updates(map[string]any{
		"status":                models.WithdrawalReservationStatusConsumed,
		"settlement_posting_id": postingID, "terminal_at": now, "updated_at": now,
	}).Error
}

func newOutboundSettlementPosting(
	withdrawal models.Withdrawal,
	account models.LedgerAccount,
	role models.LedgerPostingRole,
	amount ledger.ExactAmount,
) models.LedgerPosting {
	return models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.LedgerPostingDirectionDebit,
		Amount:       amount, Role: role,
		SourceType:   models.LedgerPostingSourceWithdrawalSettlement,
		WithdrawalID: &withdrawal.ID, CreatedBy: "evm-settlement-worker",
		EffectiveAt: time.Now().UTC(),
	}
}
