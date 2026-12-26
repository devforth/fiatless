package schemarules

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"sync"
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

func TestOutboundExactPostingsAndCrossAssetFeeReservation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	tokenAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	nativeAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	wantToken := testutil.MustParseExactAmount("90071992547409931234567890.123456")
	posting := testutil.CreditOutboundAccount(t, db, tokenAccount, wantToken)
	testutil.CreditOutboundAccount(t, db, nativeAccount, testutil.MustParseExactAmount("1.000000000000000001"))

	var balance ledger.ExactAmount
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
		FROM ledger_postings WHERE ledger_account_id = ?
	`, tokenAccount.ID).Row().Scan(&balance); err != nil {
		t.Fatalf("read exact ledger account balance: %v", err)
	}
	if balance.Cmp(wantToken) != 0 {
		t.Fatalf("ledger account balance = %s, want %s", balance.String(), wantToken.String())
	}

	if err := db.Model(&models.LedgerPosting{}).Where("id = ?", posting.ID).
		Update("amount", "1").Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("posting mutation error = %v, want append-only rejection", err)
	}
	if err := db.Where("id = ?", posting.ID).Delete(&models.LedgerPosting{}).Error; err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("posting delete error = %v, want append-only rejection", err)
	}

	overPrecision := testutil.MustParseExactAmount("0.0000001")
	overPrecisionAuditID := testutil.CreateOutboundAudit(t, db, "outbound.balance.invalid_precision")
	err := db.Omit(clause.Associations).Create(&models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: tokenAccount.ID,
		BlockchainID: tokenAccount.BlockchainID,
		ChainAssetID: tokenAccount.ChainAssetID,
		Direction:    models.LedgerPostingDirectionCredit,
		Amount:       overPrecision,
		Role:         models.LedgerPostingRoleAdjustment,
		SourceType:   models.LedgerPostingSourceOperatorAdjustment,
		AuditEventID: &overPrecisionAuditID, CreatedBy: "operator@example.test",
		EffectiveAt: time.Now().UTC(),
	}).Error
	if err == nil || !strings.Contains(err.Error(), "decimal precision") {
		t.Fatalf("over-precision posting error = %v, want exact asset precision rejection", err)
	}

	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.123456")
	const owner = "withdrawal-worker-a"
	fence := testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	if err := db.Model(&testutil.OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).
		Update("lease_owner", "withdrawal-worker-b").Error; err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("withdrawal lease theft error = %v, want fenced ownership rejection", err)
	}
	principal := testutil.NewOutboundReservation(
		tokenAccount, withdrawal, models.WithdrawalReservationPurposePrincipal,
		"25.123456", fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principal).Error; err != nil {
		t.Fatalf("create exact principal reservation: %v", err)
	}
	fee := testutil.NewOutboundReservation(
		nativeAccount, withdrawal, models.WithdrawalReservationPurposeNetworkFee,
		"0.000000000000000021", fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&fee).Error; err != nil {
		t.Fatalf("create native fee reservation for token withdrawal: %v", err)
	}

	now := time.Now().UTC()
	if err := db.Model(&testutil.WithdrawalReservation{}).Where("id = ?", fee.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "fee_estimate_replaced",
		"released_by":         owner,
		"terminal_at":         now,
		"updated_at":          now,
	}).Error; err != nil {
		t.Fatalf("release native fee reservation: %v", err)
	}
	if err := db.Model(&testutil.WithdrawalReservation{}).Where("id = ?", fee.ID).
		Update("release_reason_code", "changed").Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal reservation mutation error = %v, want immutable rejection", err)
	}

	for _, column := range [][2]string{
		{"ledger_postings", "amount"},
		{"withdrawal_reservations", "amount"},
		{"evm_account_nonce_states", "next_nonce"},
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

// A hold judges its account's balance under the account's row lock: it waits for another payout's hold or a debit that
// has not committed, and counts it.
func TestOutboundReservationsSerializeConcurrentSpend(t *testing.T) {
	t.Parallel()
	const owner = "withdrawal-worker-concurrent"
	for _, first := range []string{"another payout's hold", "a debit"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedOutboundAssetFixture(t, db)
			account := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
			testutil.CreditOutboundAccount(t, db, account, testutil.MustParseExactAmount("100"))
			hold := func() testutil.WithdrawalReservation {
				payout := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "60")
				return testutil.NewOutboundReservation(account, payout, models.WithdrawalReservationPurposePrincipal,
					"60", testutil.ClaimOutboundWithdrawal(t, db, payout.ID, owner), owner)
			}
			earlier, later := hold(), hold()
			debit := debitOf(t, db, account, "60")

			writer := db.Begin()
			t.Cleanup(func() { writer.Rollback() })
			var err error
			if first == "a debit" {
				err = writer.Omit(clause.Associations).Create(&debit).Error
			} else {
				err = writer.Omit(clause.Associations).Create(&earlier).Error
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- db.Omit(clause.Associations).Create(&later).Error }()
			testutil.WaitForLockWait(t, db, "withdrawal_reservations")
			if err := writer.Commit().Error; err != nil {
				t.Fatal(err)
			}
			testutil.RequireRefusal(t, <-done, "23514", "reservation_within_posted_balance",
				"a hold of 60 over the 40 that "+first+" left")
		})
	}
}

// Postings to one account are written one at a time: the second waits for the account's row and holds nothing, so the
// first can lock the account again, as a confirmation does before each batch it posts, and neither deadlocks.
func TestASecondPostingWaitsForItsAccountHoldingNothing(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	testutil.CreditOutboundAccount(t, db, account, testutil.MustParseExactAmount("100"))
	first, second := debitOf(t, db, account, "60"), debitOf(t, db, account, "30")

	writer := db.Begin()
	t.Cleanup(func() { writer.Rollback() })
	if err := writer.Omit(clause.Associations).Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- db.Omit(clause.Associations).Create(&second).Error }()
	testutil.WaitForLockWait(t, db, "ledger_postings")
	if err := writer.Exec(`SELECT 1 FROM ledger_accounts WHERE id = ? FOR UPDATE NOWAIT`, account.ID).Error; err != nil {
		t.Fatalf("the waiting posting holds the account: %v", err)
	}
	if err := writer.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the second posting: %v", err)
	}
}

func debitOf(t *testing.T, db *gorm.DB, account models.LedgerAccount, amount string) models.LedgerPosting {
	t.Helper()
	audit := testutil.CreateOutboundAudit(t, db, "outbound.balance.adjustment")
	return models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
		Direction: models.LedgerPostingDirectionDebit, Amount: testutil.MustParseExactAmount(amount),
		Role: models.LedgerPostingRoleAdjustment, SourceType: models.LedgerPostingSourceOperatorAdjustment,
		AuditEventID: &audit, CreatedBy: "operator@example.test", EffectiveAt: time.Now().UTC(),
	}
}

// The balance a hold is judged by is its own asset's.
func TestAHoldOnAnotherAssetsAccountIsRefused(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	native := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	testutil.CreditOutboundAccount(t, db, native, testutil.MustParseExactAmount("100"))
	const owner = "withdrawal-worker-other-account"
	payout := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	hold := testutil.NewOutboundReservation(native, payout, models.WithdrawalReservationPurposePrincipal, "1",
		testutil.ClaimOutboundWithdrawal(t, db, payout.ID, owner), owner)
	hold.ChainAssetID = fixture.TokenAssetID
	testutil.RequireRefusal(t, db.Omit(clause.Associations).Create(&hold).Error, "23514",
		"requires a matching ledger account", "a token payout's hold on the native coin's account")
}

func TestOutboundNonceSigningAndAmbiguousBroadcastReconciliation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "evm-withdrawal-worker"
	withdrawals := []models.Withdrawal{
		testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1"),
		testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "2"),
	}
	fences := []int64{
		testutil.ClaimOutboundWithdrawal(t, db, withdrawals[0].ID, owner),
		testutil.ClaimOutboundWithdrawal(t, db, withdrawals[1].ID, owner),
	}

	nonceState := testutil.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		Address:   "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NextNonce: testutil.MustParseExactAmount("7"),
	}
	if err := db.Omit(clause.Associations).Create(&nonceState).Error; err != nil {
		t.Fatalf("create EVM nonce state: %v", err)
	}

	allocations := make([]testutil.EVMNonceAllocation, 2)
	errs := make(chan error, len(allocations))
	var wg sync.WaitGroup
	for i := range allocations {
		wg.Go(func() {
			allocation := testutil.EVMNonceAllocation{
				ID: uuid.New(), NonceStateID: nonceState.ID,
				BlockchainID: fixture.BlockchainID, Address: nonceState.Address,
				WithdrawalID: withdrawals[i].ID, Generation: 1,
				Nonce: testutil.MustParseExactAmount("0"), AllocationFencingToken: 1,
				WithdrawalFencingToken: fences[i], AllocatedBy: owner,
				Status: testutil.EVMNonceAllocationStatusAllocated,
			}
			err := db.Omit(clause.Associations).Create(&allocation).Error
			if err == nil {
				allocations[i] = allocation
			}
			errs <- err
		})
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
	var reloadedState testutil.EVMAccountNonceState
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
	staleIntent := testutil.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		BlockchainID: fixture.BlockchainID,
		ChainAssetID: fixture.TokenAssetID, SigningGeneration: 2,
		WithdrawalFencingToken: withdrawalFence + 1, Protocol: testutil.OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON(fmt.Appendf(nil,
			`{"nonce":%q,"from_address":%q}`,
			allocation.Nonce.String(), allocation.Address,
		)),
		EVMNonceAllocationID: &allocation.ID, TxHash: "0x" + strings.Repeat("b", 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		SignerKeyReference: "kms://test/treasury",
		SignedBy:           owner, SignedAt: time.Now().UTC(),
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
	if err := db.Model(&testutil.SignedTransactionIntent{}).Where("id = ?", intent.ID).
		Update("signed_transaction_bytes", []byte{0x01}).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("signed bytes mutation error = %v, want immutable rejection", err)
	}

	signedAt := time.Now().UTC()
	if err := db.Model(&testutil.EVMNonceAllocation{}).Where("id = ?", allocation.ID).Updates(map[string]any{
		"status":     testutil.EVMNonceAllocationStatusSigned,
		"signed_at":  signedAt,
		"updated_at": signedAt,
	}).Error; err != nil {
		t.Fatalf("mark nonce allocation signed: %v", err)
	}

	attempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(),
		WithdrawalFencingToken: withdrawalFence, Provider: "evm-json-rpc-primary",
		WorkerID: owner, Status: testutil.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{"endpoint":"primary"}`)), StartedAt: time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(&attempt).Error; err != nil {
		t.Fatalf("persist broadcast attempt before provider call: %v", err)
	}
	completedAt := time.Now().UTC()
	safeCode := "provider_timeout_outcome_unknown"
	if err := db.Model(&testutil.OutboundBroadcastAttempt{}).Where("id = ?", attempt.ID).Updates(map[string]any{
		"status":          testutil.OutboundBroadcastAttemptStatusAmbiguous,
		"safe_error_code": safeCode,
		"completed_at":    completedAt,
		"updated_at":      completedAt,
	}).Error; err != nil {
		t.Fatalf("persist ambiguous broadcast result: %v", err)
	}
	if err := db.Model(&testutil.OutboundBroadcastAttempt{}).Where("id = ?", attempt.ID).
		Update("safe_error_code", "changed").Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal broadcast mutation error = %v, want immutable rejection", err)
	}

	reconciliation := testutil.OutboundReconciliationCase{
		ID:           uuid.New(),
		BlockchainID: fixture.BlockchainID, WithdrawalID: withdrawal.ID,
		SignedTransactionIntentID: intent.ID, BroadcastAttemptID: &attempt.ID,
		Generation: 1, ReasonCode: "ambiguous_broadcast",
		Status:      testutil.OutboundReconciliationStatusPending,
		MaxAttempts: 20, NextAttemptAt: new(time.Now().UTC()),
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
	var claimedReconciliation testutil.OutboundReconciliationCase
	if err := db.First(&claimedReconciliation, "id = ?", reconciliation.ID).Error; err != nil {
		t.Fatalf("reload claimed reconciliation case: %v", err)
	}
	reconciliationAttempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 2, AttemptToken: uuid.New(),
		WithdrawalFencingToken:     withdrawalFence,
		ReconciliationCaseID:       &reconciliation.ID,
		ReconciliationFencingToken: &claimedReconciliation.LeaseFencingToken,
		Provider:                   "evm-json-rpc-primary", WorkerID: "reconciler-a",
		Status:      testutil.OutboundBroadcastAttemptStatusStarted,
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
	if err := db.Model(&testutil.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).
		Update("lease_owner", "reconciler-b").Error; err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("reconciliation lease theft error = %v, want fenced ownership rejection", err)
	}

	attentionAt := time.Now().UTC()
	if err := db.Model(&testutil.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).Updates(map[string]any{
		"status":                 testutil.OutboundReconciliationStatusOperatorAttention,
		"lease_owner":            nil,
		"lease_acquired_at":      nil,
		"lease_expires_at":       nil,
		"attention_reason_code":  "provider_and_node_disagree",
		"attention_requested_at": attentionAt,
		"updated_at":             attentionAt,
	}).Error; err != nil {
		t.Fatalf("escalate reconciliation to operator attention: %v", err)
	}
	resolvedAt := time.Now().UTC()
	resolve := func(auditEventID any) error {
		return db.Model(&testutil.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).Updates(map[string]any{
			"status":                    testutil.OutboundReconciliationStatusResolved,
			"resolution_code":           "transaction_observed_pending",
			"resolution_actor_id":       "operator@example.test",
			"resolution_audit_event_id": auditEventID,
			"resolved_at":               resolvedAt,
			"updated_at":                resolvedAt,
		}).Error
	}
	testutil.RequireRefusal(t, resolve(nil), "23514", "operator reconciliation resolution requires an audit event",
		"resolve with no audit event")
	testutil.RequireRefusal(t, resolve(uuid.New()), "23503", "fk_outbound_reconciliation_cases_resolution_audit",
		"resolve under an audit event nobody recorded")
	if err := resolve(testutil.CreateOutboundAudit(t, db, "outbound.reconciliation.resolve")); err != nil {
		t.Fatalf("resolve operator attention with audit: %v", err)
	}
	if err := db.Model(&testutil.OutboundReconciliationCase{}).Where("id = ?", reconciliation.ID).
		Update("safe_context", datatypes.JSON([]byte(`{"changed":true}`))).Error; err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal reconciliation mutation error = %v, want immutable rejection", err)
	}
}
