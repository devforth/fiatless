package confirmationworker

import (
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A payout of the fixture's asset, linked to the fixture's transaction as the EVM lane links at detection.
func seedLinkedPayout(t *testing.T, fixture lateLinkFixture, amount string) uuid.UUID {
	t.Helper()
	withdrawalID := uuid.New()
	testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id,
				amount, destination_type, destination_address,
				fee_policy, status, max_attempts, next_attempt_at, requested_by,
				chain_transaction_id, tx_hash, broadcast_at, created_at, updated_at, external_id
			)
			SELECT ?, blockchain_id, ?, ?::numeric, 'address', ?,
			       'normal', 'confirming', 10, NULL, 'payout-event-test',
			       id, tx_hash, now(), now(), now(), gen_random_uuid()::text
			  FROM chain_transactions WHERE id = ?`,
			withdrawalID, fixture.assetID, amount,
			"TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb", fixture.transactionID)
	})
	return withdrawalID
}

func confirmThroughTheLateClaim(t *testing.T, fixture lateLinkFixture) {
	t.Helper()
	processor, err := NewProcessor(fixture.db, "payout-event-test")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToLedger(t, fixture)
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("materialize: %v", err)
	}
}

func getTransactionAmounts(t *testing.T, fixture lateLinkFixture) []map[string]string {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(fixture.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), fixture.transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	amounts := []map[string]string{}
	for _, amount := range record.Amounts {
		amounts = append(amounts, map[string]string{
			"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String(),
		})
	}
	return amounts
}

// 12.5 reached a customer address and 2.5 left as a payout, in one transaction: the install moved 10, while the
// customer's credit stays 12.5.
func TestAPayoutsConfirmationCarriesWhatGetTransactionReports(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	seedLinkedPayout(t, fixture, "2.5")
	confirmThroughTheLateClaim(t, fixture)

	want := []map[string]string{{"asset_id": fixture.assetID.String(), "amount": "10"}}
	if got := getTransactionAmounts(t, fixture); !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction amounts = %v, want %v", got, want)
	}
	confirmed := transactionEvents(t, fixture, "transaction.confirmed")
	if len(confirmed) != 1 || len(confirmed[0].Credits) != 1 || confirmed[0].Credits[0].Amount != "12.5" ||
		!reflect.DeepEqual(confirmed[0].Credits, restWallets(getTransactionRecord(t, fixture))) {
		t.Fatalf("transaction.confirmed %+v, want one crediting the customer 12.5 as getTransaction does", confirmed)
	}
}

// A transaction that failed on chain moved no principal; getTransaction agrees once the payout settles.
func TestAFailedPayoutExecutionMovesNoPrincipalInItsConfirmation(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	withdrawalID := seedLinkedPayout(t, fixture, "2.5")
	testutil.WithTriggersDisabled(t, fixture.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET succeeded = false WHERE id = ?`,
			fixture.transactionID)
	})
	confirmThroughTheLateClaim(t, fixture)

	want := []map[string]string{{"asset_id": fixture.assetID.String(), "amount": "12.5"}}
	if got := getTransactionAmounts(t, fixture); !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction amounts at confirmation = %v, want %v", got, want)
	}
	// The linked payout has no signed intent, which the schema asks of one that failed on chain.
	testutil.PastThePayoutEndingRules(t, fixture.db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'protocol_execution_failed',
			       failure_message = 'reverted on chain',
			       completed_at = now(), updated_at = now()
			 WHERE id = ?`, withdrawalID)
	})
	if got := getTransactionAmounts(t, fixture); !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction amounts after settlement = %v, want %v", got, want)
	}
}

// A late change of the install's amounts that leaves every credit as it was repeats no confirmation: the event states
// credits alone, and getTransaction the amounts.
func TestAConfirmationRepeatsOnlyWhenItsCreditsChange(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	amounts := []string{getTransactionAmounts(t, fixture)[0]["amount"]}
	for _, amount := range []string{"2.5", "1.5"} {
		seedLinkedPayout(t, fixture, amount)
		announceAgain(t, fixture)
		amounts = append(amounts, getTransactionAmounts(t, fixture)[0]["amount"])
	}
	if want := []string{"12.5", "10", "8.5"}; !reflect.DeepEqual(amounts, want) {
		t.Fatalf("premise: getTransaction amounts %v, want %v", amounts, want)
	}
	if events := transactionEvents(t, fixture, "transaction.confirmed"); len(events) != 1 {
		t.Fatalf("transaction.confirmed %+v, want the first alone: no credit changed", events)
	}
}

// Nothing writes a cancelled payout, so the lifecycle guard admits none and no event can announce one.
func TestAQueuedPayoutCannotBeCancelled(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	cancelled, failed := uuid.New(), uuid.New()
	testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
		for _, id := range []uuid.UUID{cancelled, failed} {
			testutil.MustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id,
					amount, destination_type, destination_address,
					fee_policy, status, max_attempts, next_attempt_at, requested_by,
					created_at, updated_at, external_id
				) VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'queued',
					10, now(), 'payout-event-test', now(), now(), gen_random_uuid()::text)`,
				id, fixture.blockchainID, fixture.assetID, "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb")
		}
	})

	err := fixture.db.Exec(`
		UPDATE withdrawals
		   SET status = 'cancelled', next_attempt_at = NULL,
		       completed_at = now(), updated_at = now()
		 WHERE id = ?`, cancelled).Error
	if err == nil {
		t.Fatal("a queued payout was cancelled")
	}
	testutil.RequireRefusal(t, err, "23514", "invalid withdrawal status transition queued -> cancelled",
		"cancel a queued payout")

	// The control: the same guard lets a queued payout fail.
	testutil.MustExec(t, fixture.db, `
		UPDATE withdrawals
		   SET status = 'failed', failure_code = 'insufficient_balance',
		       failure_message = 'the ledger does not cover it',
		       next_attempt_at = NULL, completed_at = now(), updated_at = now()
		 WHERE id = ?`, failed)
	var status string
	if err := fixture.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, cancelled).
		Scan(&status).Error; err != nil || !strings.EqualFold(status, "queued") {
		t.Fatalf("the refused payout is %q (err %v), want it still queued", status, err)
	}

	// Nor can a row hold it past the guard: off the queue and never completed, so the status CHECK alone answers.
	err = fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id,
				amount, destination_type, destination_address,
				fee_policy, status, max_attempts, next_attempt_at, requested_by, created_at, updated_at, external_id
			) VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'cancelled',
				10, NULL, 'payout-event-test', now(), now(), gen_random_uuid()::text)`,
			uuid.New(), fixture.blockchainID, fixture.assetID, "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb").Error
	})
	testutil.RequireRefusal(t, err, "23514", "ck_withdrawals_status", "write a cancelled payout past its guard")
}
