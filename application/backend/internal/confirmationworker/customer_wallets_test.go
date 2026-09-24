package confirmationworker

import (
	"encoding/json"
	"reflect"
	"testing"

	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func confirmedEventPayload(t *testing.T, fixture lateLinkFixture) map[string]json.RawMessage {
	t.Helper()
	var payload string
	if err := fixture.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'
	`, fixture.transactionID.String()).Scan(&payload).Error; err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("no decodable transaction.confirmed event: %v (%q)", err, payload)
	}
	return decoded
}

func getTransactionRecord(t *testing.T, fixture lateLinkFixture) *repositories.ExternalTransactionRecord {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(fixture.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), fixture.transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	return record
}

// getTransaction's wallets in the event's shape.
func restWallets(record *repositories.ExternalTransactionRecord) []statusOutboxWallet {
	var wallets []statusOutboxWallet
	for _, wallet := range record.Wallets {
		named := statusOutboxWallet{WalletID: wallet.WalletID.String(), ExternalID: wallet.ExternalID}
		for _, amount := range wallet.Amounts {
			named.Amounts = append(named.Amounts, map[string]string{
				"asset_id": amount.ChainAssetID.String(), "amount": amount.Amount.String(),
			})
		}
		wallets = append(wallets, named)
	}
	return wallets
}

// Two customer addresses, a fee at one and an outside counterparty: each address gets its own non-fee amount.
func TestAConfirmationNamesEachCustomerAddressWithItsOwnAmounts(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	var first struct {
		ID         uuid.UUID `gorm:"column:id"`
		WalletID   uuid.UUID `gorm:"column:wallet_id"`
		ExternalID string    `gorm:"column:external_id"`
		EventID    uuid.UUID `gorm:"column:event_id"`
	}
	if err := fixture.db.Raw(`
		SELECT deposit.id, deposit.wallet_id, deposit.external_id, event.id AS event_id
		  FROM deposit_wallets AS deposit, chain_events AS event
		 WHERE deposit.address = ? AND event.chain_transaction_id = ?`,
		fixture.depositAddress, fixture.transactionID).Scan(&first).Error; err != nil || first.ID == uuid.Nil {
		t.Fatalf("load the fixture's customer address: %+v (err %v)", first, err)
	}
	// Sorts before any random id but after the fixture's reference, so only a wallet_id order puts it first.
	secondID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	secondWalletID := uuid.New()
	const secondAddress, secondReference = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8", "zz-second-customer"
	mustExec(t, fixture.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, ?, now(), now())`,
		secondWalletID, secondAddress, fixture.metaID, "m/44'/195'/0'/0/2")
	mustExec(t, fixture.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', NULL, now(), 'wallets-test')`,
		secondID, fixture.blockchainID, secondWalletID, secondReference, secondAddress)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES
			(?, ?, ?, ?, 2, ?, ?, ?, 7::numeric, '7000000', 'balance_delta'),
			(?, ?, ?, ?, 3, ?, ?, ?, (-0.25)::numeric, '-250000', 'fee')`,
		uuid.New(), fixture.blockchainID, first.EventID, "deposit:"+secondAddress,
		fixture.assetID, secondWalletID, secondAddress,
		uuid.New(), fixture.blockchainID, first.EventID, "fee:"+fixture.depositAddress,
		fixture.assetID, first.WalletID, fixture.depositAddress)

	confirmThroughTheLateClaim(t, fixture)

	asset := fixture.assetID.String()
	want := []statusOutboxWallet{
		{WalletID: secondID.String(), ExternalID: secondReference, Amounts: []map[string]string{{"asset_id": asset, "amount": "7"}}},
		{WalletID: first.ID.String(), ExternalID: first.ExternalID, Amounts: []map[string]string{{"asset_id": asset, "amount": "12.5"}}},
	}
	payload := confirmedEventPayload(t, fixture)
	var wallets []statusOutboxWallet
	if err := json.Unmarshal(payload["wallets"], &wallets); err != nil || !reflect.DeepEqual(wallets, want) {
		t.Fatalf("transaction.confirmed wallets = %s (err %v), want %+v", payload["wallets"], err, want)
	}
	if got := restWallets(getTransactionRecord(t, fixture)); !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction wallets = %+v, want the event's %+v", got, want)
	}
	// The install's total is unchanged by naming its addresses.
	if got := confirmedEventAmounts(t, fixture); !reflect.DeepEqual(got, []map[string]string{{"asset_id": asset, "amount": "19.5"}}) {
		t.Fatalf("transaction.confirmed amounts = %v, want 19.5", got)
	}
}

// In the scanner's order and role the reversal runs before the events orphan; a revert with no confirmation since
// repeats nothing.
func TestARevertRepeatsOnlyTheConfirmationItUndoes(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	processor, err := NewProcessor(fixture.db, "revert-wallets-test")
	if err != nil {
		t.Fatal(err)
	}
	revert := func() {
		t.Helper()
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := runtime.Transaction(func(tx *gorm.DB) error {
				now, err := dbclock.Wall(tx)
				if err != nil {
					return err
				}
				if err := tx.Exec(`
					UPDATE chain_transactions
					   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
					       inclusion_block_hash = NULL, current_confirmation_count = 0,
					       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
					       required_position = NULL, processed_position = NULL, confirmed_at = NULL,
					       reverted_at = ?, scanner_stale = true, scanner_lag = NULL, updated_at = ?
					 WHERE id = ?`, now, now, fixture.transactionID).Error; err != nil {
					return err
				}
				if err := processor.ReverseReorgTx(t.Context(), tx, fixture.transactionID, now); err != nil {
					return err
				}
				return tx.Exec(`
					UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
					 WHERE chain_transaction_id = ?`, now, fixture.transactionID).Error
			}); err != nil {
				t.Fatalf("revert the payment: %v", err)
			}
		})
	}
	revert()
	// Seen again, then reorganised out before it confirmed.
	mustExec(t, fixture.db, `
		UPDATE chain_transactions SET state = 'detected', reverted_at = NULL, updated_at = now() WHERE id = ?`,
		fixture.transactionID)
	revert()

	lists := func(eventType string) []string {
		var wallets []string
		if err := fixture.db.Raw(`
			SELECT COALESCE(payload->'wallets', 'null')::text FROM outbox_events
			 WHERE aggregate_id = ? AND event_type = ? ORDER BY occurred_at, id`,
			fixture.transactionID.String(), eventType).Scan(&wallets).Error; err != nil {
			t.Fatal(err)
		}
		return wallets
	}
	confirmed := lists("transaction.confirmed")
	if len(confirmed) != 1 || confirmed[0] == "null" {
		t.Fatalf("transaction.confirmed wallets = %q, want one list", confirmed)
	}
	if got, want := lists("transaction.reverted"), []string{confirmed[0], "null"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("transaction.reverted wallets = %q, want the confirmation's list, then none", got)
	}
}

// A payout to an outside address moved nothing at a customer address, so neither read names one.
func TestAPayoutsConfirmationNamesNoCustomerAddress(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	mustExec(t, fixture.db, `UPDATE chain_effects SET wallet_id = NULL WHERE id = ?`, fixture.ownedEffectID)
	seedLinkedPayout(t, fixture, "2.5")
	linkTransactionToProject(t, fixture)
	processor, err := NewProcessor(fixture.db, "payout-wallets-test")
	if err != nil {
		t.Fatal(err)
	}
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "id = ?", fixture.transactionID).Error; err != nil {
		t.Fatal(err)
	}
	// Nothing owned is left for a claim to post, so build the confirmation's payload directly.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		return processor.appendStatusOutbox(tx, &transaction, "transaction.confirmed", models.ChainTransactionStateConfirmed, now)
	}); err != nil {
		t.Fatalf("announce the payout: %v", err)
	}

	payload := confirmedEventPayload(t, fixture)
	if wallets, named := payload["wallets"]; named {
		t.Fatalf("the payout's transaction.confirmed names customer addresses %s, want none", wallets)
	}
	if got, want := confirmedEventAmounts(t, fixture), []map[string]string{
		{"asset_id": fixture.assetID.String(), "amount": "-2.5"},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("transaction.confirmed amounts = %v, want the payout's %v", got, want)
	}
	if record := getTransactionRecord(t, fixture); len(record.Wallets) != 0 {
		t.Fatalf("getTransaction wallets = %+v, want none", record.Wallets)
	}
}
