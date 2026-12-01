package confirmationworker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Off EVM a payout's lane links it as it settles, after its transaction confirmed, and the docs send such a payout's
// followers to its withdrawal.* events: the confirming step leaves a Tron payout to its lane and announces nothing.
func TestTheConfirmingStepLeavesANonEVMPayoutToItsLane(t *testing.T) {
	t.Parallel()
	fixture := seedTronNetwork(t)
	landTronPayout(t, &fixture, false)
	transactionID := fixture.transactionID
	// Another transaction's announcement is no reason to announce this one.
	mustExec(t, fixture.db, `
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type, aggregate_id, payload, occurred_at, available_at, created_at)
		VALUES (gen_random_uuid(), 'test:another transaction', 'transaction.confirmed', 'chain_transaction', ?, '{}',
			clock_timestamp(), clock_timestamp(), clock_timestamp())`, uuid.NewString())
	// Nor are its network's customer addresses, a payout to one, or its destination being a customer's on another network.
	elsewhere := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		SELECT ?, chain_id, 'Tron elsewhere', 'TRX', 'tron-elsewhere' FROM blockchains WHERE id = ?`,
		elsewhere, fixture.blockchainID)
	addTronCustomer(t, fixture.db, elsewhere, fixture.signer.Address(), payoutDestination(t, fixture))
	const customer = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
	addTronCustomer(t, fixture.db, fixture.blockchainID, fixture.signer.Address(), customer)
	mustExec(t, fixture.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id)
		SELECT gen_random_uuid(), blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount,
		       destination_type, ?, fee_policy, 'queued', now(), requested_by, now(), now(), gen_random_uuid()::text
		  FROM withdrawals WHERE id = ?`, customer, fixture.withdrawalID)

	processor, err := NewProcessor(fixture.db, "tron-payout-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("confirm the payout's transaction: %v", err)
	}
	var state struct {
		Transaction string `gorm:"column:transaction"`
		Payout      string `gorm:"column:payout"`
		Roles       int64  `gorm:"column:roles"`
		Events      int64  `gorm:"column:events"`
	}
	read := func() {
		t.Helper()
		if err := fixture.db.Raw(`
			SELECT (SELECT state FROM chain_transactions WHERE id = ?) AS transaction,
			       (SELECT status FROM withdrawals WHERE id = ?) AS payout,
			       (SELECT count(*) FROM project_chain_transaction_roles WHERE chain_transaction_id = ?) AS roles,
			       (SELECT count(*) FROM outbox_events
			         WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ?) AS events`,
			transactionID, fixture.withdrawalID, transactionID, transactionID.String()).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
	}
	read()
	if state.Transaction != "confirmed" || state.Payout != "broadcast" || state.Roles != 0 || state.Events != 0 {
		t.Fatalf("after the confirming step: %+v, want the transaction confirmed and the payout left broadcast, "+
			"unseen and unannounced", state)
	}
	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron payout: %v", err)
	}
	// Linked after its transaction confirmed, like an EVM payout whose send's answer was lost, yet not announced late.
	err = processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream)
	if !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("a pass after its lane settled it = %v, want ErrNoTransaction", err)
	}
	read()
	if state.Payout != "confirmed" || state.Roles != 1 || state.Events != 0 {
		t.Fatalf("after its lane settled it: %+v, want it confirmed and visible with no transaction event", state)
	}
}

// A Tron payout to one of the install's own customer addresses is linked as it settles, after its transaction
// confirmed: the confirmation waits until then and says what getTransaction does, and the credit posts at once.
func TestATronPayoutToACustomerAddressIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	fixture := seedTronNetwork(t)
	walletID := landTronPayout(t, &fixture, true)
	transactionID := fixture.transactionID

	processor, err := NewProcessor(fixture.db, "tron-payout-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	var amounts []string
	announced := func() {
		t.Helper()
		if err := fixture.db.Raw(`
			SELECT COALESCE(payload->'amounts', '[]')::text FROM outbox_events
			 WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ? ORDER BY occurred_at, id`,
			transactionID.String()).Scan(&amounts).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("confirm the payout's transaction: %v", err)
	}
	announced()
	var credits int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE effect.wallet_id = ?`, walletID).Scan(&credits).Error; err != nil {
		t.Fatal(err)
	}
	if len(amounts) != 0 || credits != 1 {
		t.Fatalf("at confirmation: events %v and %d credit postings, want none and the customer's credit", amounts, credits)
	}
	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron payout: %v", err)
	}
	for _, want := range []error{nil, ErrNoTransaction} {
		if err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream); !errors.Is(err, want) {
			t.Fatalf("a pass after its lane settled it = %v, want %v", err, want)
		}
	}
	announced()
	store, err := repositories.NewSQLExternalAPIStore(fixture.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	if len(record.Amounts) != 1 || !record.Amounts[0].Amount.IsZero() || len(amounts) != 1 ||
		amounts[0] != `[{"amount": "0", "asset_id": "`+fixture.assetID.String()+`"}]` {
		t.Fatalf("transaction events %v and getTransaction %+v, want one transaction.confirmed and both at 0",
			amounts, record.Amounts)
	}
}

// A Tron payout to one of the install's customer addresses whose transfer missed it credits no one, so nothing makes its
// transaction a deposit: it is still announced, once, after the payout settles, as getTransaction reports it.
func TestATronPayoutThatMissedItsCustomerAddressIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	treasuryOnly := func(t *testing.T, db *gorm.DB, id uuid.UUID) { testutil.RecordShortPayoutTransfer(t, db, id, "0") }
	for _, cell := range []struct {
		name                 string
		succeeded            bool
		record               func(*testing.T, *gorm.DB, uuid.UUID)
		ruling, payout, paid string
	}{
		{"moved nothing", true, nil, "", "failed", ""},
		{"reverted", false, nil, "", "failed", ""},
		{"unclear, ruled failed", true, treasuryOnly, "failed", "failed", ""},
		{"unclear, ruled delivered", true, treasuryOnly, "delivered", "confirmed", "-2.5"},
	} {
		t.Run(cell.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			addTronCustomer(t, f.db, f.blockchainID, f.signer.Address(), payoutDestination(t, f))
			f.txHash = f.broadcastPayout(t)
			f.transactionID = landTronPayoutPastTheCount(t, f, f.txHash, cell.succeeded, cell.record)
			read := lateLinkFixture{db: f.db, transactionID: f.transactionID}
			drain := func() DrainResult {
				t.Helper()
				result, err := drainAsRuntime(t, f.db, f.blockchainID, lateLinkStream)
				if err != nil || result.Disposition != DrainCaughtUp {
					t.Fatalf("drain = %+v, %v", result, err)
				}
				return result
			}
			drain()
			var roles []string
			if err := f.db.Raw(`SELECT role FROM project_chain_transaction_roles WHERE chain_transaction_id = ?`,
				f.transactionID).Scan(&roles).Error; err != nil {
				t.Fatal(err)
			}
			if events := transactionEvents(t, read, ""); len(roles) != 0 || len(events) != 0 {
				t.Fatalf("premise: confirmed with roles %v and events %+v, want neither", roles, events)
			}

			err := f.store.SettleNext(t.Context(), "tron-settler")
			if cell.ruling != "" {
				if !errors.Is(err, outbound.ErrSettlementRefused) {
					t.Fatalf("settle the unclear transfer = %v, want it refused until an operator rules", err)
				}
				if _, err := ruleAsRuntime(t, f, cell.ruling); err != nil {
					t.Fatalf("rule %s: %v", cell.ruling, err)
				}
				err = f.store.SettleNext(t.Context(), "tron-settler")
			}
			if err != nil {
				t.Fatalf("settle the Tron payout: %v", err)
			}
			drain()

			var status string
			if err := f.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID).Scan(&status).Error; err != nil {
				t.Fatal(err)
			}
			reported := getTransactionAmounts(t, read)
			want := []map[string]string{}
			if cell.paid != "" {
				want = append(want, map[string]string{"asset_id": f.assetID.String(), "amount": cell.paid})
			}
			if status != cell.payout || !reflect.DeepEqual(reported, want) {
				t.Fatalf("premise: the payout is %s and getTransaction %v, want %s and %v", status, reported, cell.payout, want)
			}
			events := transactionEvents(t, read, "")
			if len(events) != 1 || events[0].Type != "transaction.confirmed" || events[0].Generation != 1 ||
				events[0].Wallets != nil || len(events[0].Amounts) != len(want) ||
				(len(want) > 0 && !reflect.DeepEqual(events[0].Amounts, want)) {
				t.Fatalf("events %+v, want one transaction.confirmed of generation 1 carrying %v and no customer", events, want)
			}
			if idle := drain(); idle.Processed != 0 {
				t.Fatalf("an idle drain processed %d, want nothing left to claim", idle.Processed)
			}
		})
	}
}

// A Tron payout's transaction a reorganisation reverts, while detected, once confirmed or once settled, and that is
// included again. Nothing was announced, so the revert takes nothing back; once it confirms again and the payout has
// settled, it is announced as getTransaction reports it, to an outside address too, and then nothing is left to claim.
func TestARevertedTronPayoutTransactionIsAnnouncedAgainOnceSettled(t *testing.T) {
	t.Parallel()
	for _, variant := range []struct {
		name                                string
		customer, confirmFirst, settleFirst bool
		paid                                string
	}{
		{"outside address, reorged while detected", false, false, false, "-2.5"},
		{"outside address, reorged once confirmed", false, true, false, "-2.5"},
		{"outside address, reorged once settled", false, true, true, "-2.5"},
		{"customer address, reorged while detected", true, false, false, "0"},
		{"customer address, reorged once confirmed", true, true, false, "0"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			fixture := seedTronNetwork(t)
			landTronPayout(t, &fixture, variant.customer)
			processor, err := NewProcessor(fixture.db, "tron-payout-confirmations")
			if err != nil {
				t.Fatal(err)
			}
			drain := func() {
				t.Helper()
				for range 8 {
					err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream)
					if errors.Is(err, ErrNoTransaction) {
						return
					}
					if err != nil {
						t.Fatalf("confirm: %v", err)
					}
				}
				t.Fatal("the confirmation worker never ran out of work")
			}
			settle := func() {
				t.Helper()
				if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
					t.Fatalf("settle the Tron payout: %v", err)
				}
				drain()
			}
			if variant.confirmFirst {
				drain()
			}
			if variant.settleFirst {
				settle()
			}
			projectCanonicalOrphan(t, fixture.db, fixture.transactionID, "tron-reorg")
			reincludeTron(t, fixture.db, fixture.transactionID)
			drain()
			if !variant.settleFirst {
				settle()
			}

			read := lateLinkFixture{db: fixture.db, transactionID: fixture.transactionID}
			reported := getTransactionAmounts(t, read)
			var state struct {
				Payout     string `gorm:"column:payout"`
				Generation int64  `gorm:"column:generation"`
			}
			if err := fixture.db.Raw(`
				SELECT (SELECT status FROM withdrawals WHERE id = ?) AS payout,
				       (SELECT canonicality_generation FROM chain_transactions WHERE id = ?) AS generation`,
				fixture.withdrawalID, fixture.transactionID).Scan(&state).Error; err != nil {
				t.Fatal(err)
			}
			paid := []map[string]string{{"asset_id": fixture.assetID.String(), "amount": variant.paid}}
			if state.Payout != "confirmed" || !reflect.DeepEqual(reported, paid) {
				t.Fatalf("premise: the payout is %s and getTransaction %v, want confirmed and %v", state.Payout, reported, paid)
			}
			events := transactionEvents(t, read, "")
			if len(events) != 2 || events[0].Type != "transaction.reverted" || events[0].Amounts != nil ||
				events[0].Wallets != nil {
				t.Fatalf("events %+v, want a revert that takes nothing back, then a confirmation", events)
			}
			if last := events[1]; last.Type != "transaction.confirmed" || last.Generation != state.Generation ||
				!reflect.DeepEqual(last.Amounts, reported) {
				t.Fatalf("the last event %+v, want a transaction.confirmed of generation %d carrying %v",
					last, state.Generation, reported)
			}
			ends := testutil.MerchantEndStates(t, fixture.db, "chain_transaction", fixture.transactionID.String())
			if !reflect.DeepEqual(ends, []string{"transaction.confirmed/confirmed"}) {
				t.Fatalf("a merchant ends at %v", ends)
			}
		})
	}
}

// A broadcast Tron payout whose transaction the scanner holds past its count; to a customer address, its credit is
// attributed and the transaction a deposit, as the canonical writer stores them. Returns the customer's wallet.
func landTronPayout(t *testing.T, fixture *tronReorgFixture, customer bool) uuid.UUID {
	t.Helper()
	var walletID uuid.UUID
	destination := payoutDestination(t, *fixture)
	if customer {
		walletID = addTronCustomer(t, fixture.db, fixture.blockchainID, fixture.signer.Address(), destination)
	}
	execution, err := fixture.store.Claim(context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}
	fixture.transactionID = landTronPayoutPastTheCount(t, *fixture, prepared.TxHash, true, testutil.RecordPayoutTransfer)
	fixture.txHash = prepared.TxHash
	if customer {
		mustExec(t, fixture.db, `
			UPDATE chain_effects SET wallet_id = ?
			 WHERE address = ? AND amount > 0
			   AND event_id IN (SELECT id FROM chain_events WHERE chain_transaction_id = ?)`,
			walletID, destination, fixture.transactionID)
		mustExec(t, fixture.db, `
			INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			VALUES (?, ?, 'deposit', now())`, fixture.transactionID, fixture.blockchainID)
	}
	return walletID
}

func payoutDestination(t *testing.T, fixture tronReorgFixture) string {
	t.Helper()
	var destination string
	if err := fixture.db.Raw(`SELECT destination_address FROM withdrawals WHERE id = ?`, fixture.withdrawalID).
		Scan(&destination).Error; err != nil {
		t.Fatal(err)
	}
	return destination
}

// A customer address on the network, beside its treasury; the network must have no wallets yet. Returns its wallet.
func addTronCustomer(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, treasury, address string) uuid.UUID {
	t.Helper()
	metaID, walletID := uuid.New(), uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, treasury, blockchainID)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0', now(), now()), (?, ?, ?, 1, 'm/44''/195''/0''/0/1', now(), now())`,
		uuid.New(), treasury, metaID, walletID, address, metaID)
	mustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'own-customer', 'tron_base58check', 'tron_base58check', ?, 'active', NULL, now(), 'tron-test')`,
		uuid.New(), blockchainID, walletID, address)
	return walletID
}

// As the scanner sees a reverted transaction again: canonical in the same block, not yet confirmed.
func reincludeTron(t *testing.T, db *gorm.DB, transactionID uuid.UUID) {
	t.Helper()
	mustExec(t, db, `
		UPDATE chain_events SET status = 'canonical', finality = 'provisional', updated_at = clock_timestamp()
		 WHERE chain_transaction_id = ?`, transactionID)
	mustExec(t, db, `
		UPDATE chain_transactions AS transaction
		   SET state = 'detected', reverted_at = NULL, confirmed_at = NULL,
		       inclusion_block_id = inclusion.block_id, inclusion_position = inclusion.block_position,
		       inclusion_block_hash = inclusion.block_hash,
		       current_confirmation_count = 0, remaining_confirmation_count = transaction.required_confirmation_count,
		       progress_percent = 0, processed_position = NULL, confirmation_calculated_at = clock_timestamp(),
		       scanner_stale = false, scanner_lag = 0, updated_at = clock_timestamp()
		  FROM (SELECT block_id, block_position, block_hash FROM chain_events WHERE chain_transaction_id = ? LIMIT 1)
		       AS inclusion
		 WHERE transaction.id = ? AND transaction.state = 'reverted'`, transactionID, transactionID)
}

// The payout's transaction as the live scanner stores it, and the scanner already past its count; record writes what
// its transfer moved, nil for nothing.
func landTronPayoutPastTheCount(
	t *testing.T, fixture tronReorgFixture, txHash string, succeeded bool, record func(*testing.T, *gorm.DB, uuid.UUID),
) uuid.UUID {
	t.Helper()
	blockHash, blockID := strings.Repeat("5b", 32), uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, fixture.blockchainID, blockHash, strings.Repeat("5c", 32))
	policyID, required, version := ConfirmationPolicyHead(t, fixture.db, fixture.blockchainID)
	transactionID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, fee, raw_fee, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, 42, ?, 'detected', ?, ?, 0.1, '100000', ?, ?, 'count', ?, 0, ?, 0, now(), false)`,
		transactionID, fixture.blockchainID, txHash, blockID, blockHash, succeeded, fixture.signer.Address(),
		policyID, version, required, required)
	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical', 'provisional', 1, now())`,
		eventID, fixture.blockchainID, blockID, blockHash, transactionID, "tron:"+txHash+":fee", txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES (?, ?, ?, ?, 0, ?, ?, -0.1, '-100000', 'fee')`,
		uuid.New(), fixture.blockchainID, eventID, "payer:"+fixture.signer.Address(), fixture.assetID,
		fixture.signer.Address())
	if record != nil {
		record(t, fixture.db, transactionID)
	}
	mustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, observed_position = ? WHERE blockchain_id = ?`,
		42+required, 41+required, fixture.blockchainID)
	return transactionID
}
