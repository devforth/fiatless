package repositories_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Parity with transaction.confirmed: a transaction that failed on chain moved no principal, even before
// its payout settles failed; one whose outcome is unknown still counts.
func TestGetTransactionLeavesOutAPayoutWhoseTransactionFailedOnChain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		succeeded any
		want      []string
	}{
		{"failed on chain", false, []string{}},
		{"outcome unknown", nil, []string{"-25.25"}},
		{"succeeded", true, []string{"-25.25"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedOutboundAssetFixture(t, db)
			policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
			transactionID := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xpayout")
			seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "withdrawal")
			seedConfirmingWithdrawal(t, db, fixture, "25.25", transactionID, "0xpayout")
			testutil.WithTriggersDisabled(t, db, "chain_transactions", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_transactions SET succeeded = ? WHERE id = ?`,
					tc.succeeded, transactionID)
			})

			got := []string{}
			testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{fixture.BlockchainID}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				record, err := store.GetTransaction(t.Context(), transactionID)
				if err != nil {
					t.Fatalf("getTransaction as the runtime role: %v", err)
				}
				for _, amount := range record.Amounts {
					got = append(got, amount.Amount.String())
				}
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("getTransaction amounts = %v, want %v", got, tc.want)
			}
		})
	}
}

// Linked the way EVM settlement links it: confirming, not yet settled.
func seedConfirmingWithdrawal(
	t *testing.T, db *gorm.DB, fixture testutil.OutboundAssetFixture, amount string, transactionID uuid.UUID, txHash string,
) {
	t.Helper()
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, amount)
	testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, "amounts-fixture")
	now := time.Now().UTC()
	testutil.MustExec(t, db, `
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
		 WHERE id = ?`, txHash, now, now, withdrawal.ID)
	// The fixture's payout signed nothing.
	testutil.PastThePayoutEndingRules(t, db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirming', chain_transaction_id = ?, updated_at = ?
			 WHERE id = ?`, transactionID, now, withdrawal.ID)
	})
}
