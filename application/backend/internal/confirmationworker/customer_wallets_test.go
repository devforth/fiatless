package confirmationworker

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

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

// A credit as transaction.* events and getTransaction name it, without the asset's code both carry beside its id.
type namedCredit struct {
	WalletID   string `json:"wallet_id"`
	ExternalID string `json:"external_id"`
	AssetID    string `json:"asset_id"`
	Amount     string `json:"amount"`
}

// Credits in the order events and getTransaction list them: by wallet_id, then asset_id.
func sortedCredits(credits ...namedCredit) []namedCredit {
	slices.SortFunc(credits, func(a, b namedCredit) int {
		return cmp.Or(strings.Compare(a.WalletID, b.WalletID), strings.Compare(a.AssetID, b.AssetID))
	})
	return credits
}

// getTransaction's credits in the event's shape; nil when it names none.
func restWallets(record *repositories.ExternalTransactionRecord) []namedCredit {
	var credits []namedCredit
	for _, credit := range record.Credits {
		credits = append(credits, namedCredit{WalletID: credit.WalletID.String(), ExternalID: credit.ExternalID,
			AssetID: credit.ChainAssetID.String(), Amount: credit.Amount.String()})
	}
	return credits
}

// Two customer addresses paid by an outside counterparty: each address gets its own amount.
func TestAConfirmationNamesEachCustomerAddressWithItsOwnAmounts(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	var first struct {
		ID         uuid.UUID `gorm:"column:id"`
		ExternalID string    `gorm:"column:external_id"`
		EventID    uuid.UUID `gorm:"column:event_id"`
	}
	if err := fixture.db.Raw(`
		SELECT deposit.id, deposit.external_id, event.id AS event_id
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
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, ?, now(), now())`,
		secondWalletID, secondAddress, fixture.metaID, "m/44'/195'/0'/0/2")
	mustExec(t, fixture.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, ?, 'tron_base58check', ?, 'active', 'wallets-test')`,
		secondID, fixture.blockchainID, secondWalletID, secondReference, secondAddress)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 2, ?, ?, ?, 7::numeric, '7000000', 'balance_delta')`,
		uuid.New(), fixture.blockchainID, first.EventID, "deposit:"+secondAddress,
		fixture.assetID, secondWalletID, secondAddress)

	confirmThroughTheLateClaim(t, fixture)

	asset := fixture.assetID.String()
	want := []namedCredit{
		{WalletID: secondID.String(), ExternalID: secondReference, AssetID: asset, Amount: "7"},
		{WalletID: first.ID.String(), ExternalID: first.ExternalID, AssetID: asset, Amount: "12.5"},
	}
	payload := confirmedEventPayload(t, fixture)
	var credits []namedCredit
	if err := json.Unmarshal(payload["credits"], &credits); err != nil || !reflect.DeepEqual(credits, want) {
		t.Fatalf("transaction.confirmed credits = %s (err %v), want %+v", payload["credits"], err, want)
	}
	record := getTransactionRecord(t, fixture)
	if got := restWallets(record); !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction credits = %+v, want the event's %+v", got, want)
	}
	// Codes beside the ids, the same in the event and in getTransaction.
	var coded []statusOutboxCredit
	var network string
	if err := json.Unmarshal(payload["credits"], &coded); err != nil || json.Unmarshal(payload["network"], &network) != nil {
		t.Fatalf("transaction.confirmed codes: %s on %s (err %v)", payload["credits"], payload["network"], err)
	}
	if code := record.Credits[0].Asset; code == "" || coded[0].Asset != code || coded[1].Asset != code ||
		record.Network == "" || network != record.Network {
		t.Fatalf("transaction.confirmed names %s on %q, getTransaction %s on %q", payload["credits"], network,
			code, record.Network)
	}
	// The install's total is unchanged by naming its addresses.
	if got := getTransactionAmounts(t, fixture); !reflect.DeepEqual(got, []map[string]string{{"asset_id": asset, "amount": "19.5"}}) {
		t.Fatalf("getTransaction amounts = %v, want 19.5", got)
	}
}

// The scanner's order and role: the reversal runs before the events orphan.
func revertThroughTheScanner(t *testing.T, fixture lateLinkFixture) {
	t.Helper()
	processor, err := NewProcessor(fixture.db, "revert-wallets-test")
	if err != nil {
		t.Fatal(err)
	}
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
				 WHERE chain_transaction_id = ? AND status <> 'orphaned'`, now, fixture.transactionID).Error
		}); err != nil {
			t.Fatalf("revert the payment: %v", err)
		}
	})
}

// A revert with no confirmation since repeats nothing.
func TestARevertRepeatsOnlyTheConfirmationItUndoes(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	revertThroughTheScanner(t, fixture)
	// Seen again, then reorganised out before it confirmed.
	mustExec(t, fixture.db, `
		UPDATE chain_transactions SET state = 'detected', reverted_at = NULL, updated_at = now() WHERE id = ?`,
		fixture.transactionID)
	revertThroughTheScanner(t, fixture)

	lists := func(eventType string) []string {
		var credits []string
		if err := fixture.db.Raw(`
			SELECT (payload->'credits')::text FROM outbox_events
			 WHERE aggregate_id = ? AND event_type = ? ORDER BY occurred_at, id`,
			fixture.transactionID.String(), eventType).Scan(&credits).Error; err != nil {
			t.Fatal(err)
		}
		return credits
	}
	confirmed := lists("transaction.confirmed")
	if len(confirmed) != 1 || confirmed[0] == "[]" {
		t.Fatalf("transaction.confirmed credits = %q, want one list", confirmed)
	}
	// The second revert ends a generation no confirmation was sent for: the payment's events came before, so it is sent.
	if got, want := lists("transaction.reverted"), []string{confirmed[0], "[]"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("transaction.reverted credits = %q, want the confirmation's list, then none", got)
	}
}

// A payout to an outside address moved nothing at a customer address, so no read names one and no
// transaction.confirmed announces it: it is no payment, and its payout.* events say what it did.
func TestAPayoutsConfirmationNamesNoCustomerAddress(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	mustExec(t, fixture.db, `UPDATE chain_effects SET wallet_id = NULL WHERE id = ?`, fixture.ownedEffectID)
	seedLinkedPayout(t, fixture, "2.5")
	linkTransactionToLedger(t, fixture)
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

	if events := transactionEvents(t, fixture, ""); len(events) != 0 {
		t.Fatalf("the payout's transaction sent %+v, want no transaction.* event", events)
	}
	if got, want := getTransactionAmounts(t, fixture), []map[string]string{
		{"asset_id": fixture.assetID.String(), "amount": "-2.5"},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction amounts = %v, want the payout's %v", got, want)
	}
	if record := getTransactionRecord(t, fixture); len(record.Credits) != 0 || slices.Contains(record.Types, "payment") {
		t.Fatalf("getTransaction credits %+v as %v, want none, and no payment", record.Credits, record.Types)
	}
}

// The console's customer_payments rows for the fixture's transaction, in the event's shape.
func consolePayments(t *testing.T, fixture lateLinkFixture) []namedCredit {
	t.Helper()
	var rows []struct {
		WalletID   string `gorm:"column:deposit_wallet_id"`
		ExternalID string `gorm:"column:customer"`
		AssetID    string `gorm:"column:chain_asset_id"`
		Amount     string `gorm:"column:amount"`
	}
	if err := fixture.db.Raw(`
		SELECT deposit_wallet_id::text AS deposit_wallet_id, customer,
		       chain_asset_id::text AS chain_asset_id, trim_scale(amount)::text AS amount
		  FROM customer_payments WHERE chain_transaction_id = ?
		 ORDER BY deposit_wallet_id, chain_asset_id`, fixture.transactionID).Scan(&rows).Error; err != nil {
		t.Fatalf("read customer_payments: %v", err)
	}
	var credits []namedCredit
	for _, row := range rows {
		credits = append(credits, namedCredit{WalletID: row.WalletID, ExternalID: row.ExternalID, AssetID: row.AssetID,
			Amount: row.Amount})
	}
	return credits
}

// Writes transaction at its block as the scanner does, as the runtime role; returns its id.
func writeAsScanner(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, transaction canonical.Transaction, options ...canonical.Option,
) uuid.UUID {
	t.Helper()
	var transactionID uuid.UUID
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, options...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(t.Context(), canonical.Batch{
			BlockchainID: blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "own-spend:test", Status: models.ChainEventStatusCanonical,
			Finality:     models.ChainFinalityProvisional,
			Transactions: []canonical.Transaction{transaction},
		}); err != nil {
			t.Fatalf("write the transaction: %v", err)
		}
		if err := runtime.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
			blockchainID, transaction.TxHash).Row().Scan(&transactionID); err != nil {
			t.Fatalf("load the transaction: %v", err)
		}
	})
	return transactionID
}

// Writes transaction at its block, confirms it and reads it as the role that does all three in production. Returns its
// id and whom transaction.confirmed, getTransaction and customer_payments name.
func confirmAndName(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string, transaction canonical.Transaction,
	options ...canonical.Option,
) (uuid.UUID, map[string][]namedCredit) {
	t.Helper()
	transactionID := writeAsScanner(t, db, blockchainID, transaction, options...)
	return transactionID, confirmNamed(t, db, blockchainID, stream, transactionID, transaction.Block)
}

// Moves the stream's checkpoint to block and confirms; the event read is the newest transaction.confirmed, none when
// the transaction names no customer and so sent none.
func confirmNamed(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string, transactionID uuid.UUID,
	block canonical.BlockReference,
) map[string][]namedCredit {
	t.Helper()
	var rest []namedCredit
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)
			ON CONFLICT (blockchain_id, stream) DO UPDATE
			   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
			       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
			       observed_hash = EXCLUDED.observed_hash, version = chain_sync_checkpoints.version + 1`,
			uuid.New(), blockchainID, stream, block.Position+1, block.ID, block.Hash, block.Position, block.Hash)
		processor, err := NewProcessor(runtime, "own-spend-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), blockchainID, stream); err != nil {
			t.Fatalf("confirm the transaction: %v", err)
		}
		store, err := repositories.NewSQLExternalAPIStore(runtime, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		record, err := store.GetTransaction(t.Context(), transactionID)
		if err != nil {
			t.Fatalf("getTransaction: %v", err)
		}
		rest = restWallets(record)
	})

	var current struct {
		State      string `gorm:"column:state"`
		Generation int64  `gorm:"column:canonicality_generation"`
	}
	if err := db.Raw(`SELECT state, canonicality_generation FROM chain_transactions WHERE id = ?`, transactionID).
		Scan(&current).Error; err != nil || current.State != "confirmed" {
		t.Fatalf("premise: the transaction is %+v after the confirmation (err %v)", current, err)
	}
	// The newest of this generation: an earlier generation's says nothing of this one.
	fixture := lateLinkFixture{db: db, transactionID: transactionID}
	var event []namedCredit
	for _, confirmed := range transactionEvents(t, fixture, "transaction.confirmed") {
		if confirmed.Generation == current.Generation {
			event = confirmed.Credits
		}
	}
	return map[string][]namedCredit{
		"transaction.confirmed": event,
		"getTransaction":        rest,
		"customer_payments":     consolePayments(t, fixture),
	}
}

// Each of our wallets' net per asset in the transaction, before any own-spend rule: "address asset amount".
func walletNets(t *testing.T, db *gorm.DB, transactionID uuid.UUID) []string {
	t.Helper()
	var nets []string
	if err := db.Raw(`
		SELECT wallet.address || ' ' || net.chain_asset_id || ' ' || trim_scale(net.wallet_amount)
		  FROM wallet_transactions AS net JOIN wallets AS wallet ON wallet.id = net.wallet_id
		 WHERE net.chain_transaction_id = ? ORDER BY 1`, transactionID).Scan(&nets).Error; err != nil {
		t.Fatalf("read the wallets' nets: %v", err)
	}
	return nets
}

// customer_payments' rule in the event, getTransaction and the console alike; the install's amounts keep every leg.
func TestOnlyMoneyFromOutsideNamesACustomer(t *testing.T) {
	t.Parallel()
	const outsider = "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb"
	outside := func(lateLinkFixture) *string { return new(outsider) }
	noSender := func(lateLinkFixture) *string { return nil }
	treasury := func(f lateLinkFixture) string { return f.treasuryAddress }
	lowerTreasury := func(f lateLinkFixture) string { return strings.ToLower(f.treasuryAddress) }
	for _, tc := range []struct {
		name   string
		sender func(lateLinkFixture) *string
		eip155 bool
		// One of our addresses also pays this much in the transaction.
		payer  func(lateLinkFixture) string
		paying string
		paid   bool
		total  string
	}{
		{name: "an outside payer", sender: outside, paid: true, total: "12.5"},
		{name: "no sender, as on Bitcoin", sender: noSender, paid: true, total: "12.5"},
		{name: "the treasury: a gas top-up or a payout",
			sender: func(f lateLinkFixture) *string { return new(f.treasuryAddress) }, total: "12.5"},
		{name: "the customer address itself",
			sender: func(f lateLinkFixture) *string { return new(f.depositAddress) }, total: "12.5"},
		{name: "no sender, and the customer address spends more than it receives", sender: noSender,
			payer: func(f lateLinkFixture) string { return f.depositAddress }, paying: "20", total: "-7.5"},
		{name: "no sender, and the customer address also pays in it", sender: noSender,
			payer: func(f lateLinkFixture) string { return f.depositAddress }, paying: "2", total: "10.5"},
		{name: "no sender, and the treasury pays in it: a Bitcoin payout into a customer address",
			sender: noSender, payer: treasury, paying: "13", total: "12.5"},
		{name: "the treasury in lower case, a different address on tron",
			sender: func(f lateLinkFixture) *string { return new(strings.ToLower(f.treasuryAddress)) }, paid: true, total: "12.5"},
		{name: "the treasury in lower case on eip155",
			sender: func(f lateLinkFixture) *string { return new(strings.ToLower(f.treasuryAddress)) }, eip155: true, total: "12.5"},
		{name: "the treasury pays in lower case, a different address on tron",
			sender: outside, payer: lowerTreasury, paying: "13", paid: true, total: "12.5"},
		// An outsider signed it, and the treasury ends it with less of the asset: an issuer's forced transfer, say.
		{name: "the treasury pays in lower case on eip155",
			sender: outside, payer: lowerTreasury, paying: "13", eip155: true, total: "12.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := seedConfirmedTransactionWithoutVisibility(t)
			var customer struct {
				ID         string    `gorm:"column:id"`
				WalletID   uuid.UUID `gorm:"column:wallet_id"`
				ExternalID string    `gorm:"column:external_id"`
				EventID    uuid.UUID `gorm:"column:event_id"`
			}
			if err := fixture.db.Raw(`
				SELECT deposit.id::text AS id, deposit.wallet_id, deposit.external_id, event.id AS event_id
				  FROM deposit_wallets AS deposit, chain_events AS event
				 WHERE deposit.address = ? AND event.chain_transaction_id = ?`,
				fixture.depositAddress, fixture.transactionID).Scan(&customer).Error; err != nil || customer.ID == "" {
				t.Fatalf("load the fixture's customer address: %+v (err %v)", customer, err)
			}
			mustExec(t, fixture.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
				tc.sender(fixture), fixture.transactionID)
			if tc.payer != nil {
				payer := tc.payer(fixture)
				// Only the customer's own leg names its wallet; the treasury's effects have none.
				var walletID *uuid.UUID
				if payer == fixture.depositAddress {
					walletID = &customer.WalletID
				}
				mustExec(t, fixture.db, `
					INSERT INTO chain_effects (
						id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
						wallet_id, address, amount, raw_amount, kind
					) VALUES (?, ?, ?, ?, 2, ?, ?, ?, -(?::numeric), ?, 'balance_delta')`,
					uuid.New(), fixture.blockchainID, customer.EventID, "spend:"+payer,
					fixture.assetID, walletID, payer, tc.paying, "-"+tc.paying+"000000")
			}
			if tc.eip155 {
				testutil.WithTriggersDisabled(t, fixture.db, "chain_runtime_identities", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `UPDATE chain_runtime_identities SET namespace = 'eip155' WHERE blockchain_id = ?`,
						fixture.blockchainID)
				})
				// No trigger follows a namespace: the product never changes one.
				testutil.MustExec(t, fixture.db, `
					SELECT recount_wallet_movements_of_wallets(ARRAY(SELECT id FROM wallets))`)
			}
			linkTransactionToLedger(t, fixture)
			var rest []namedCredit
			// Confirmed and read as the role that does both in production.
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				processor, err := NewProcessor(runtime, "customer-payments-test")
				if err != nil {
					t.Fatal(err)
				}
				if err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream); err != nil {
					t.Fatalf("confirm the payment: %v", err)
				}
				store, err := repositories.NewSQLExternalAPIStore(runtime, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				record, err := store.GetTransaction(t.Context(), fixture.transactionID)
				if err != nil {
					t.Fatalf("getTransaction: %v", err)
				}
				rest = restWallets(record)
			})

			var want []namedCredit
			if tc.paid {
				want = []namedCredit{{WalletID: customer.ID, ExternalID: customer.ExternalID,
					AssetID: fixture.assetID.String(), Amount: "12.5"}}
			}
			// Only a payment is announced: a confirmation naming no customer sends no transaction.confirmed.
			confirmed := transactionEvents(t, fixture, "transaction.confirmed")
			if len(confirmed) != len(want) {
				t.Fatalf("transaction.confirmed %+v, want %d", confirmed, len(want))
			}
			var event []namedCredit
			if len(confirmed) > 0 {
				event = confirmed[0].Credits
			}
			for read, got := range map[string][]namedCredit{
				"transaction.confirmed": event,
				"getTransaction":        rest,
				"customer_payments":     consolePayments(t, fixture),
			} {
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s names %+v, want %+v", read, got, want)
				}
			}
			if got := getTransactionAmounts(t, fixture); !reflect.DeepEqual(got,
				[]map[string]string{{"asset_id": fixture.assetID.String(), "amount": tc.total}}) {
				t.Errorf("getTransaction amounts = %v, want the install's %s", got, tc.total)
			}
			// The confirmation stores the verdict it named the customer by, for the readers that ask it by key.
			var stored []bool
			if err := fixture.db.Raw(`SELECT sent_by_own_wallet FROM own_spend_verdicts
			                           WHERE chain_transaction_id = ? AND chain_asset_id = ?`,
				fixture.transactionID, fixture.assetID).Scan(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if want := []bool{!tc.paid}; tc.total == "-7.5" && len(stored) != 0 ||
				tc.total != "-7.5" && !reflect.DeepEqual(stored, want) {
				t.Errorf("stored verdicts = %v, want %v (none for a customer who credited nothing)", stored, want)
			}
		})
	}
}

type creditKey struct{ wallet, asset string }

// Credits is nil where the event lists none.
type deliveredEvent struct {
	Type       string
	Generation int64
	OccurredAt time.Time
	Inclusion  string
	Credits    []namedCredit
}

// The transaction's events of eventType, or of every type when it is empty, oldest first.
func transactionEvents(t *testing.T, fixture lateLinkFixture, eventType string) []deliveredEvent {
	t.Helper()
	var rows []struct {
		EventType  string    `gorm:"column:event_type"`
		Payload    string    `gorm:"column:payload"`
		OccurredAt time.Time `gorm:"column:occurred_at"`
	}
	if err := fixture.db.Raw(`
		SELECT event_type, payload::text AS payload, occurred_at FROM outbox_events
		 WHERE aggregate_id = ? AND (? = '' OR event_type = ?) ORDER BY occurred_at, id`,
		fixture.transactionID.String(), eventType, eventType).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var events []deliveredEvent
	for _, row := range rows {
		var payload struct {
			Generation int64         `json:"generation"`
			Inclusion  string        `json:"block_hash"`
			Credits    []namedCredit `json:"credits"`
		}
		if err := json.Unmarshal([]byte(row.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Credits) == 0 {
			payload.Credits = nil
		}
		events = append(events, deliveredEvent{Type: row.EventType, Generation: payload.Generation,
			OccurredAt: row.OccurredAt, Inclusion: payload.Inclusion, Credits: payload.Credits})
	}
	return events
}

// Another customer address on the fixture's network; returns its wallet.
func addCustomer(t *testing.T, fixture lateLinkFixture, address, reference string, index int) uuid.UUID {
	t.Helper()
	walletID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`,
		walletID, address, fixture.metaID, index, fmt.Sprintf("m/44'/195'/0'/0/%d", index))
	mustExec(t, fixture.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, ?, 'tron_base58check', ?, 'active', 'wallets-test')`,
		uuid.New(), fixture.blockchainID, walletID, reference, address)
	return walletID
}

// A token admitted after the confirmation: history adds an observed event at the inclusion block.
func addLateEffect(t *testing.T, fixture lateLinkFixture, walletID *uuid.UUID, address, amount string) {
	t.Helper()
	var inclusion struct {
		BlockID   uuid.UUID `gorm:"column:inclusion_block_id"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
		TxHash    string    `gorm:"column:tx_hash"`
	}
	if err := fixture.db.Raw(`SELECT inclusion_block_id, inclusion_block_hash, tx_hash FROM chain_transactions WHERE id = ?`,
		fixture.transactionID).Scan(&inclusion).Error; err != nil || inclusion.BlockHash == "" {
		t.Fatalf("load the inclusion: %+v (err %v)", inclusion, err)
	}
	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'tron_trc20_transfer', 'indexer',
			'observed', 'provisional', 1, now(), now(), now())`,
		eventID, fixture.blockchainID, inclusion.BlockID, inclusion.BlockHash, fixture.transactionID,
		"tron:"+inclusion.TxHash+":late:"+address, inclusion.TxHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
		uuid.New(), fixture.blockchainID, eventID, "late:"+address,
		fixture.assetID, walletID, address, amount, amount+"000000")
}

func processNext(t *testing.T, fixture lateLinkFixture) error {
	t.Helper()
	processor, err := NewProcessor(fixture.db, "wallets-test")
	if err != nil {
		t.Fatal(err)
	}
	return processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream)
}

// Announces the fixture's transaction again, as a late claim does.
func announceAgain(t *testing.T, fixture lateLinkFixture) {
	t.Helper()
	processor, err := NewProcessor(fixture.db, "wallets-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		var transaction models.ChainTransaction
		if err := tx.First(&transaction, "id = ?", fixture.transactionID).Error; err != nil {
			return err
		}
		return processor.appendStatusOutbox(tx, &transaction, "transaction.confirmed", models.ChainTransactionStateConfirmed, now)
	}); err != nil {
		t.Fatalf("announce again: %v", err)
	}
}

// A credit that posts after the confirmation repeats it, same generation, naming every customer; nothing new, no repeat.
func TestALateCreditRepeatsTheConfirmationWithEveryCustomer(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	first := restWallets(getTransactionRecord(t, fixture))
	announceAgain(t, fixture)
	if got := transactionEvents(t, fixture, "transaction.confirmed"); len(got) != 1 {
		t.Fatalf("an unchanged confirmation was repeated: %d events", len(got))
	}

	const lateAddress = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
	lateWalletID := addCustomer(t, fixture, lateAddress, "late-customer", 2)
	addLateEffect(t, fixture, &lateWalletID, lateAddress, "7")
	// The first customer's amount moves too, so a revert naming its first amount fails.
	var firstWalletID uuid.UUID
	if err := fixture.db.Raw(`SELECT wallet_id FROM deposit_wallets WHERE address = ?`,
		fixture.depositAddress).Row().Scan(&firstWalletID); err != nil {
		t.Fatal(err)
	}
	addLateEffect(t, fixture, &firstWalletID, fixture.depositAddress, "2")
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("the late-event claim: %v", err)
	}
	rest := restWallets(getTransactionRecord(t, fixture))
	if len(first) != 1 || len(rest) != 2 || !slices.ContainsFunc(rest, func(credit namedCredit) bool {
		return credit.WalletID == first[0].WalletID && credit.Amount == "14.5"
	}) {
		t.Fatalf("getTransaction names %+v then %+v, want one customer, then two with the first at 14.5", first, rest)
	}
	confirmed := transactionEvents(t, fixture, "transaction.confirmed")
	if len(confirmed) != 2 || confirmed[0].Generation != confirmed[1].Generation {
		t.Fatalf("transaction.confirmed events = %+v, want the first and one repeat of its generation", confirmed)
	}
	if !reflect.DeepEqual(confirmed[0].Credits, first) || !reflect.DeepEqual(confirmed[1].Credits, rest) {
		t.Fatalf("confirmations name %+v then %+v, want getTransaction's %+v then %+v",
			confirmed[0].Credits, confirmed[1].Credits, first, rest)
	}

	if err := processNext(t, fixture); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("a pass with nothing late = %v, want ErrNoTransaction", err)
	}
	announceAgain(t, fixture)
	if got := transactionEvents(t, fixture, "transaction.confirmed"); len(got) != 2 {
		t.Fatalf("an unchanged repeat was repeated: %d events", len(got))
	}
	const thirdAddress = "TKzxdSv2FZKQrEqkKVgp5DcwEXBEKMg2Ax"
	thirdWalletID := addCustomer(t, fixture, thirdAddress, "third-customer", 3)
	addLateEffect(t, fixture, &thirdWalletID, thirdAddress, "3")
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("the second late-event claim: %v", err)
	}
	rest = restWallets(getTransactionRecord(t, fixture))
	if got := transactionEvents(t, fixture, "transaction.confirmed"); len(rest) != 3 || len(got) != 3 ||
		!reflect.DeepEqual(got[2].Credits, rest) {
		t.Fatalf("after a second late credit the confirmations are %+v, want a third naming %+v", got, rest)
	}

	revertThroughTheScanner(t, fixture)
	// The confirmations credit the first customer differently, so only the newest amount passes.
	if reverted := transactionEvents(t, fixture, "transaction.reverted"); len(reverted) != 1 ||
		!reflect.DeepEqual(reverted[0].Credits, rest) {
		t.Fatalf("transaction.reverted = %+v, want one restating the newest confirmation's %+v", reverted, rest)
	}
}

// The fixture names no sender, so a late debit at the treasury makes the payment our own spend: the repeat names no one,
// the revert both confirmations' customers.
func TestARevertNamesEveryCustomerItsConfirmationsNamed(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	first := restWallets(getTransactionRecord(t, fixture))
	// Two other payments' confirmations of the same generation, one names another customer and one no one, and this
	// payment's own of another generation, which named no one.
	mustExec(t, fixture.db, `
		INSERT INTO outbox_events
		SELECT (jsonb_populate_record(event, jsonb_build_object('id', gen_random_uuid(), 'aggregate_id', other.payment,
		        'deduplication_key', gen_random_uuid(),
		        'payload', event.payload || jsonb_build_object('generation', other.generation, 'credits', other.credits)))).*
		  FROM outbox_events AS event
		 CROSS JOIN LATERAL (VALUES
		       (gen_random_uuid()::text, 1, jsonb_set(event.payload->'credits', '{0,wallet_id}', to_jsonb(gen_random_uuid()))),
		       (gen_random_uuid()::text, 1, '[]'), (event.aggregate_id, 9, '[]')) AS other (payment, generation, credits)
		 WHERE event.aggregate_id = ? AND event.event_type = 'transaction.confirmed'`, fixture.transactionID.String())
	addLateEffect(t, fixture, nil, fixture.treasuryAddress, "-13")
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("the late-event claim: %v", err)
	}
	if rest := getTransactionRecord(t, fixture).Credits; len(first) != 1 || len(rest) != 0 {
		t.Fatalf("getTransaction names %+v then %+v, want one customer then none", first, rest)
	}
	// The repeat that empties the list still goes: a merchant sets the credit it took back to 0 on it.
	confirmed := slices.DeleteFunc(transactionEvents(t, fixture, "transaction.confirmed"),
		func(event deliveredEvent) bool { return event.Generation == 9 })
	if len(confirmed) != 2 || !reflect.DeepEqual(confirmed[0].Credits, first) || confirmed[1].Credits != nil {
		t.Fatalf("transaction.confirmed events = %+v, want %+v then a repeat naming no one", confirmed, first)
	}
	// Announced, it stays a payment, though it now names no one.
	payments, err := repositoriesStore(t, fixture.db).ListTransactions(t.Context(),
		repositories.TransactionListQuery{Type: "payment", Limit: 10})
	if types := getTransactionRecord(t, fixture).Types; err != nil || len(payments) != 1 ||
		payments[0].ID != fixture.transactionID || !slices.Equal(types, []string{"payment"}) {
		t.Fatalf("listed as a payment: %d (err %v), its types %v; want it, a payment", len(payments), err, types)
	}
	revertThroughTheScanner(t, fixture)
	if reverted := transactionEvents(t, fixture, "transaction.reverted"); len(reverted) != 1 ||
		!reflect.DeepEqual(reverted[0].Credits, first) {
		t.Fatalf("transaction.reverted = %+v, want one naming %+v", reverted, first)
	}
}

// Late events take the customer's credit back and make the payment our own spend: no customer is credited any more, yet
// the verdict the first confirmation stored is restated, so readers asking it by key see the change.
func TestALateEventThatEndsEveryCreditRestatesTheStoredVerdict(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	first := restWallets(getTransactionRecord(t, fixture))
	var walletID uuid.UUID
	if err := fixture.db.Raw(`SELECT wallet_id FROM deposit_wallets WHERE address = ?`,
		fixture.depositAddress).Row().Scan(&walletID); err != nil || len(first) != 1 {
		t.Fatalf("the first confirmation names %+v (err %v), want one customer", first, err)
	}
	addLateEffect(t, fixture, &walletID, fixture.depositAddress, "-"+first[0].Amount)
	addLateEffect(t, fixture, nil, fixture.treasuryAddress, "-13")
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("the late-event claim: %v", err)
	}
	var stored []bool
	if err := fixture.db.Raw(`SELECT sent_by_own_wallet FROM own_spend_verdicts WHERE chain_transaction_id = ?`,
		fixture.transactionID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, []bool{true}) {
		t.Fatalf("the stored verdict after the late events = %v, want [true]", stored)
	}
}

// payments.md, "Credit a customer": apply an event newer than the last applied, by generation and then occurred_at,
// and set each credit from it; never add.
func creditsAfter(events []deliveredEvent) map[creditKey]string {
	credited := map[creditKey]string{}
	var applied *deliveredEvent
	for _, event := range events {
		if applied != nil && (event.Generation < applied.Generation ||
			event.Generation == applied.Generation && !event.OccurredAt.After(applied.OccurredAt)) {
			continue
		}
		applied = &event
		for key := range credited {
			credited[key] = "0"
		}
		if event.Type == "transaction.confirmed" {
			for _, credit := range event.Credits {
				credited[creditKey{credit.WalletID, credit.AssetID}] = credit.Amount
			}
		}
	}
	for key, amount := range credited {
		if amount == "0" {
			delete(credited, key)
		}
	}
	return credited
}

func restCredits(t *testing.T, fixture lateLinkFixture) map[creditKey]string {
	t.Helper()
	credits := map[creditKey]string{}
	for _, credit := range restWallets(getTransactionRecord(t, fixture)) {
		credits[creditKey{credit.WalletID, credit.AssetID}] = credit.Amount
	}
	return credits
}

func permutations(events []deliveredEvent) [][]deliveredEvent {
	if len(events) <= 1 {
		return [][]deliveredEvent{append([]deliveredEvent(nil), events...)}
	}
	var all [][]deliveredEvent
	for index := range events {
		rest := append(append([]deliveredEvent(nil), events[:index]...), events[index+1:]...)
		for _, tail := range permutations(rest) {
			all = append(all, append([]deliveredEvent{events[index]}, tail...))
		}
	}
	return all
}

// Confirmed, repeated for a late credit, reverted, confirmed again paying a third customer, reverted again: each prefix
// of the real payloads, delivered in every order and each twice, must end at what getTransaction showed after that
// prefix's newest event.
func TestCreditsSetFromTheNewestEventEndWhereTheChainDid(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	truth := []map[creditKey]string{restCredits(t, fixture)}
	const lateAddress = "TKzxdSv2FZKQrEqkKVgp5DcwEXBEKMg2Ax"
	lateWalletID := addCustomer(t, fixture, lateAddress, "late-customer", 3)
	addLateEffect(t, fixture, &lateWalletID, lateAddress, "7")
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("the late-event claim: %v", err)
	}
	truth = append(truth, restCredits(t, fixture))
	revertThroughTheScanner(t, fixture)
	truth = append(truth, restCredits(t, fixture))

	// Seen again in the same block, now also paying a third customer.
	const thirdAddress = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
	thirdWalletID := addCustomer(t, fixture, thirdAddress, "third-customer", 2)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) SELECT ?, blockchain_id, event_id, ?, 2, chain_asset_id, ?, ?, 4.5::numeric, '4500000', 'balance_delta'
		    FROM chain_effects WHERE id = ?`,
		uuid.New(), "deposit:"+thirdAddress, thirdWalletID, thirdAddress, fixture.ownedEffectID)
	mustExec(t, fixture.db, `
		UPDATE chain_events SET status = 'canonical', updated_at = now() WHERE chain_transaction_id = ?`,
		fixture.transactionID)
	mustExec(t, fixture.db, `
		UPDATE chain_transactions AS transaction
		   SET state = 'detected', reverted_at = NULL, scanner_stale = false, scanner_lag = 0, updated_at = now(),
		       inclusion_block_id = block.id, inclusion_position = block.position, inclusion_block_hash = block.block_hash
		  FROM chain_blocks AS block
		 WHERE transaction.id = ? AND block.blockchain_id = transaction.blockchain_id AND block.position = 1`,
		fixture.transactionID)
	if err := processNext(t, fixture); err != nil {
		t.Fatalf("confirm the payment again: %v", err)
	}
	truth = append(truth, restCredits(t, fixture))
	revertThroughTheScanner(t, fixture)
	truth = append(truth, restCredits(t, fixture))
	if len(truth[0]) != 1 || len(truth[1]) != 2 || len(truth[3]) != 3 || len(truth[2])+len(truth[4]) != 0 {
		t.Fatalf("getTransaction credits per step = %v, want one customer, two, none, three, none", truth)
	}

	events := transactionEvents(t, fixture, "")
	if len(events) != 5 {
		t.Fatalf("the cycle emitted %d events, want five: %+v", len(events), events)
	}

	for delivered := 1; delivered <= len(events); delivered++ {
		for _, order := range permutations(events[:delivered]) {
			var twice []deliveredEvent
			for _, event := range order {
				twice = append(twice, event, event)
			}
			for _, sequence := range [][]deliveredEvent{order, twice} {
				if got := creditsAfter(sequence); !reflect.DeepEqual(got, truth[delivered-1]) {
					t.Errorf("delivered %v: credits %v, want getTransaction's %v", describe(sequence), got, truth[delivered-1])
				}
			}
		}
	}
}

func describe(events []deliveredEvent) []string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		names = append(names, fmt.Sprintf("%s#%d", strings.TrimPrefix(event.Type, "transaction."), event.Generation))
	}
	return names
}
