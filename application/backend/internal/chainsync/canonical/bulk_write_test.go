package canonical

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An eip155 network, its native asset and one active deposit wallet stored EIP-55; one canonical block.
type bulkFixture struct {
	db                    *gorm.DB
	blockchainID, assetID uuid.UUID
	walletID, depositID   uuid.UUID
	revision              int64
	deposit, sender       string
	blockID               uuid.UUID
	blockHash             string
	one, minusOne         ledger.ExactAmount
	eventTime             time.Time
}

func seedBulkFixture(t *testing.T) *bulkFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := &bulkFixture{db: db, blockchainID: uuid.New(), walletID: uuid.New(), depositID: uuid.New(), blockID: uuid.New(),
		deposit: "0xD5000000000000000000000000000000000000a1", sender: "0x" + strings.Repeat("5e", 20),
		blockHash: "0x" + strings.Repeat("b1", 32)}
	coinID, chainID := uuid.New(), uuid.New()
	code := "bulk-" + f.blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Ether', 'ETH')`,
		coinID, code)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`,
		chainID, code, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Bulk write test', 'ETH', 'testnet')`,
		f.blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: "eip155", Reference: "11155111",
		NativeDecimals: 18, RequiredConfirmations: 2,
		ProvisioningReason: "bulk write test", VerificationSource: "test",
	}}, "bulk-write-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	if err := db.Raw(`SELECT id, registered_revision FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		f.blockchainID).Row().Scan(&f.assetID, &f.revision); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, f.blockchainID, "0x"+strings.Repeat("70", 20))
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 1, 'm/44''/60''/0''/0/1', now(), now())`, f.walletID, f.deposit, metaID)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, 'bulk-customer', 'evm_hex', ?, 'active', 'bulk-write-test')`,
		f.depositID, f.blockchainID, f.walletID, f.deposit)
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 100, ?, ?, now(), 'canonical')`,
		f.blockID, f.blockchainID, f.blockHash, "0x"+strings.Repeat("b0", 32))
	var err error
	if f.one, err = ledger.ExactAmountFromAtomic(big.NewInt(1), 18); err != nil {
		t.Fatal(err)
	}
	if f.minusOne, err = ledger.ExactAmountFromAtomic(big.NewInt(-1), 18); err != nil {
		t.Fatal(err)
	}
	f.eventTime = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	return f
}

// One transaction paying the deposit address 1 wei n times, as a multi-send does.
func (f *bulkFixture) payment(hash string, n int) Transaction {
	blockID := f.blockID
	sender := f.sender
	transaction := Transaction{TxHash: hash, Block: BlockReference{ID: &blockID, Position: 100, Hash: f.blockHash},
		SenderAddress: &sender}
	for index := range n {
		key := fmt.Sprintf("evm:%s:log:%d", hash, index)
		transaction.Events = append(transaction.Events, Event{EventKey: key, TxID: hash, EventKind: "transfer",
			EventTime: &f.eventTime, Effects: []Effect{
				{EffectKey: "from", EffectIndex: 0, ChainAssetID: f.assetID, Address: f.sender, Amount: f.minusOne,
					RawAmount: "-1", Kind: models.ChainEffectKindBalanceDelta},
				{EffectKey: "to", EffectIndex: 1, ChainAssetID: f.assetID, Address: f.deposit, Amount: f.one,
					RawAmount: "1", Kind: models.ChainEffectKindBalanceDelta},
			}})
	}
	return transaction
}

// Writes the transaction and returns the result and how many statements it took.
func (f *bulkFixture) write(t *testing.T, transaction Transaction) (Result, int) {
	t.Helper()
	writer, err := NewWriter(f.db, WithAddressMode(f.blockchainID, AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	session, statements := testutil.CaptureSQL(f.db)
	if err := session.Transaction(func(tx *gorm.DB) error {
		result, err = writer.WriteTx(t.Context(), tx, f.batch(transaction))
		return err
	}); err != nil {
		t.Fatalf("write %s: %v", transaction.TxHash, err)
	}
	return result, len(*statements)
}

func (f *bulkFixture) batch(transaction Transaction) Batch {
	return Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: f.revision, Source: models.ChainEventSourceNode,
		Provider: "bulk-test", Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		Transactions: []Transaction{transaction},
	}
}

type bulkState struct {
	Events, Named, Unnamed, Roles int
}

func (f *bulkFixture) state(t *testing.T, hash string) bulkState {
	t.Helper()
	var state bulkState
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM chain_events WHERE chain_transaction_id = payment.id AND status = 'canonical')
		           AS events,
		       (SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		         WHERE event.chain_transaction_id = payment.id AND effect.wallet_id = ?) AS named,
		       (SELECT count(*) FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		         WHERE event.chain_transaction_id = payment.id AND effect.wallet_id IS NULL) AS unnamed,
		       (SELECT count(*) FROM ledger_chain_transaction_roles
		         WHERE chain_transaction_id = payment.id AND role = 'deposit') AS roles
		  FROM chain_transactions AS payment WHERE payment.blockchain_id = ? AND payment.tx_hash = ?`,
		f.walletID, f.blockchainID, hash).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// An operator changing the asset's state holds its row: the scanner writes a payment of the asset beside it.
func TestAPaymentIsWrittenWhileADoorHoldsItsAsset(t *testing.T) {
	f := seedBulkFixture(t)
	writer, err := NewWriter(f.db, WithAddressMode(f.blockchainID, AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	door := f.db.Begin()
	defer door.Rollback()
	testutil.MustExec(t, door, `SELECT 1 FROM chain_assets WHERE id = ? FOR NO KEY UPDATE`, f.assetID)
	testutil.MustExec(t, door, `
		UPDATE chain_assets SET withdraw_enabled = false, updated_at = clock_timestamp() WHERE id = ?`, f.assetID)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `SET LOCAL lock_timeout = '3s'`)
		_, err := writer.WriteTx(t.Context(), tx, f.batch(f.payment("0x"+strings.Repeat("d0", 32), 1)))
		return err
	}); err != nil {
		t.Fatalf("the scanner's write waited for the door: %v", err)
	}
}

// A multi-send paying one of our addresses many times is written, and written again, in as many statements as one
// paying it a few times (within the rows one statement takes): owners are found once, rows go in and are reconciled
// together.
func TestAPaymentsEventsAreWrittenInStatementsThatDoNotGrowWithThem(t *testing.T) {
	f := seedBulkFixture(t)
	small, large := f.payment("0x"+strings.Repeat("a1", 32), 20), f.payment("0x"+strings.Repeat("a2", 32), 450)

	// Added but not enabled: the deposit side stays unnamed.
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET state = 'pending_validation', reason_code = 'listed',
		deposit_enabled = false, withdraw_enabled = false WHERE id = ?`, f.assetID)
	for _, transaction := range []Transaction{small, large} {
		result, _ := f.write(t, transaction)
		n := len(transaction.Events)
		if result.EventsCreated != n || result.EffectsCreated != 2*n ||
			result.WalletEffects != 0 || result.LedgerLinksCreated != 0 {
			t.Fatalf("first write of %d events: %+v", n, result)
		}
		if got := f.state(t, transaction.TxHash); got != (bulkState{Events: n, Unnamed: 2 * n}) {
			t.Fatalf("after the first write of %d events: %+v", n, got)
		}
	}

	// Enabled now: writing the same block again names the stored deposit effects.
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET state = 'active', reason_code = NULL WHERE id = ?`, f.assetID)
	var rewrites []int
	for _, transaction := range []Transaction{small, large} {
		result, statements := f.write(t, transaction)
		rewrites = append(rewrites, statements)
		n := len(transaction.Events)
		if result.EventsCreated != 0 || result.EffectsCreated != 0 ||
			result.WalletEffects != n || result.LedgerLinksCreated != 1 {
			t.Fatalf("second write of %d stored events: %+v", n, result)
		}
		if got := f.state(t, transaction.TxHash); got != (bulkState{Events: n, Named: n, Unnamed: n, Roles: 1}) {
			t.Fatalf("after the second write of %d stored events: %+v", n, got)
		}
	}
	if rewrites[0] != rewrites[1] {
		t.Errorf("writing 20 stored events took %d statements, 450 took %d", rewrites[0], rewrites[1])
	}

	// New events of an enabled asset are named as they go in.
	var fresh []int
	for _, transaction := range []Transaction{
		f.payment("0x"+strings.Repeat("a3", 32), 20), f.payment("0x"+strings.Repeat("a4", 32), 450),
	} {
		result, statements := f.write(t, transaction)
		fresh = append(fresh, statements)
		n := len(transaction.Events)
		if result.EventsCreated != n || result.EffectsCreated != 2*n ||
			result.WalletEffects != n || result.LedgerLinksCreated != 1 {
			t.Fatalf("write of %d new events of an enabled asset: %+v", n, result)
		}
		if got := f.state(t, transaction.TxHash); got != (bulkState{Events: n, Named: n, Unnamed: n, Roles: 1}) {
			t.Fatalf("after the write of %d new events of an enabled asset: %+v", n, got)
		}
	}
	if fresh[0] != fresh[1] {
		t.Errorf("writing 20 new events took %d statements, 450 took %d", fresh[0], fresh[1])
	}
}

// eip155 addresses fold case, so two customers stored under one address in two spellings own no payment to it.
func TestAPaymentToAnAddressTwoCustomersHoldIsRefused(t *testing.T) {
	f := seedBulkFixture(t)
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatal(err)
	}
	twin, twinDeposit := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/60''/0''/0/2', now(), now())`, twin, strings.ToLower(f.deposit), metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, 'bulk-twin', 'evm_hex', ?, 'active', 'bulk-write-test')`,
		twinDeposit, f.blockchainID, twin, strings.ToLower(f.deposit))
	writer, err := NewWriter(f.db, WithAddressMode(f.blockchainID, AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	_, err = writer.Write(t.Context(), Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: f.revision, Source: models.ChainEventSourceNode,
		Provider: "bulk-test", Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		Transactions: []Transaction{f.payment("0x"+strings.Repeat("a5", 32), 3)},
	})
	if !errors.Is(err, ErrAmbiguousOwnership) {
		t.Fatalf("a payment to an address two customers hold: %v", err)
	}
	var stored int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("the refused payment left %d transactions (err %v)", stored, err)
	}
}

// As the scanner's rewind leaves block 100.
func (f *bulkFixture) rewind(t *testing.T) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = NULL, processed_position = NULL,
		       confirmation_calculated_at = now(), scanner_stale = true, scanner_lag = NULL,
		       reverted_at = now(), updated_at = now()
		 WHERE inclusion_block_id = ?`, f.blockID)
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = now() WHERE block_id = ?`,
		f.blockID)
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET status = 'orphaned', updated_at = now() WHERE id = ?`, f.blockID)
}

// A reorg moves the payment to block 101, whose decoding names one event differently: that event is retired and
// written anew, while the two that agree move with the transaction.
func TestAReincludedEventWhoseHeaderChangedIsSuperseded(t *testing.T) {
	f := seedBulkFixture(t)
	hash := "0x" + strings.Repeat("a6", 32)
	f.write(t, f.payment(hash, 3))
	f.rewind(t)
	moved, movedHash := uuid.New(), "0x"+strings.Repeat("b2", 32)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 101, ?, ?, now(), 'canonical')`,
		moved, f.blockchainID, movedHash, "0x"+strings.Repeat("b9", 32))

	reincluded := f.payment(hash, 3)
	reincluded.Block = BlockReference{ID: &moved, Position: 101, Hash: movedHash}
	changed := reincluded.Events[1].EventKey
	reincluded.Events[1].Metadata = []byte(`{"log_index":7}`)
	result, _ := f.write(t, reincluded)
	if result.TransactionsCreated != 0 || result.EventsCreated != 1 || result.EffectsCreated != 2 {
		t.Fatalf("the re-inclusion with one event named differently: %+v, want that event alone written anew", result)
	}
	var got struct{ Moved, Rederived, Retired int64 }
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE status = 'canonical' AND block_hash = ?) AS moved,
		       count(*) FILTER (WHERE event_key = ? AND status = 'canonical' AND metadata->>'log_index' = '7')
		           AS rederived,
		       count(*) FILTER (WHERE event_key LIKE ? AND status = 'orphaned' AND block_hash = ?) AS retired
		  FROM chain_events WHERE blockchain_id = ?`,
		movedHash, changed, changed+"#superseded:%", f.blockHash, f.blockchainID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.Moved != 3 || got.Rederived != 1 || got.Retired != 1 {
		t.Fatalf("after the re-inclusion: %+v, want 3 events at block 101, one of them re-derived, and its old one retired",
			got)
	}
}

// A retired event's key ends in "#superseded:<id>": no incoming event may name one.
func TestAnIncomingEventKeyNamingARetiredEventIsRefused(t *testing.T) {
	blockID, hash := uuid.New(), "0x"+strings.Repeat("a8", 32)
	batch := func(key string) Batch {
		return Batch{BlockchainID: uuid.New(), AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "bulk-test", Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
			Transactions: []Transaction{{TxHash: hash,
				Block:  BlockReference{ID: &blockID, Position: 100, Hash: "0x" + strings.Repeat("b1", 32)},
				Events: []Event{{EventKey: key, TxID: hash, EventKind: "transfer"}}}}}
	}
	writer := &Writer{}
	if _, err := writer.prepare(batch("evm:" + hash + ":log:1")); err != nil {
		t.Fatalf("an ordinary key: %v", err)
	}
	_, err := writer.prepare(batch("evm:" + hash + ":log:1#superseded:" + uuid.NewString()))
	if !errors.Is(err, ErrInvalidBatch) || !strings.Contains(err.Error(), "suffix of a retired event") {
		t.Fatalf("a key naming a retired event: %v, want it refused as one", err)
	}
}

// Every row the writer keeps, less the events' updated_at, which each write of their block moves.
func (f *bulkFixture) rows(t *testing.T) string {
	t.Helper()
	var rows string
	if err := f.db.Raw(`
		SELECT string_agg(kept.line, E'\n' ORDER BY kept.line) FROM (
			SELECT to_jsonb(payment)::text AS line FROM chain_transactions AS payment WHERE blockchain_id = @network
			UNION ALL SELECT (to_jsonb(event) - 'updated_at')::text FROM chain_events AS event WHERE blockchain_id = @network
			UNION ALL SELECT to_jsonb(effect)::text FROM chain_effects AS effect WHERE blockchain_id = @network
			UNION ALL SELECT to_jsonb(role)::text FROM ledger_chain_transaction_roles AS role
			           WHERE blockchain_id = @network) AS kept`,
		map[string]any{"network": f.blockchainID}).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// A block read again, after a crash or a cleared halt, changes no row; a fee and an outcome it did not know at first
// are filled once and never taken back.
func TestABlockWrittenAgainChangesNoRow(t *testing.T) {
	f := seedBulkFixture(t)
	unknown := f.payment("0x"+strings.Repeat("a8", 32), 2)
	known, succeeded, raw := unknown, true, "1"
	known.Fee, known.RawFee, known.Succeeded = &f.one, &raw, &succeeded
	f.write(t, unknown)
	first := f.rows(t)
	f.write(t, known)
	filled := f.rows(t)
	var stored models.ChainTransaction
	if err := f.db.First(&stored, "tx_hash = ?", known.TxHash).Error; err != nil {
		t.Fatal(err)
	}
	if filled == first || stored.Fee == nil || stored.Fee.Cmp(f.one) != 0 || stored.Succeeded == nil || !*stored.Succeeded {
		t.Fatalf("the fee and the outcome were not filled: %+v", stored)
	}
	for name, again := range map[string]Transaction{"the same answer": known, "an answer without them": unknown} {
		if result, _ := f.write(t, again); result != (Result{WalletEffects: 2}) {
			t.Errorf("%s, written again: %+v, want nothing created", name, result)
		}
		if rows := f.rows(t); rows != filled {
			t.Errorf("%s, written again, changed the rows from\n%s\nto\n%s", name, filled, rows)
		}
	}
}

// Another writer retires the event after this one's insert met its key and before it reads the row: nothing disagrees,
// so the block fails without a conflict and is written on the next try.
func TestAnEventGoneBeforeItsSecondReadIsWrittenOnTheNextTry(t *testing.T) {
	f := seedBulkFixture(t)
	hash := "0x" + strings.Repeat("a9", 32)
	f.write(t, f.payment(hash, 1))
	f.rewind(t)
	retired := false
	if err := f.db.Callback().Query().Before("gorm:query").Register("retire_first", func(tx *gorm.DB) {
		if retired || tx.Statement.Table != "chain_events" {
			return
		}
		retired = true
		testutil.MustExec(t, f.db, `UPDATE chain_events SET event_key = event_key || '#superseded:' || id`)
	}); err != nil {
		t.Fatal(err)
	}
	writer, err := NewWriter(f.db, WithAddressMode(f.blockchainID, AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `UPDATE chain_blocks SET status = 'canonical' WHERE id = ?`, f.blockID)
	_, err = writer.Write(t.Context(), f.batch(f.payment(hash, 1)))
	if err == nil || errors.Is(err, ErrContentConflict) || !strings.Contains(err.Error(), "changed while its block was written") {
		t.Fatalf("an event retired before its second read: %v, want an ordinary error", err)
	}
	if !retired {
		t.Fatal("the event was never retired beside the write")
	}
	if result, _ := f.write(t, f.payment(hash, 1)); result.EventsCreated != 1 || result.EffectsCreated != 2 {
		t.Fatalf("the next try wrote %+v, want the event", result)
	}
}

// Two walks race to insert one transaction: the loser read its clock first and stamps nothing before the winner's
// created_at, which the CHECKs refuse.
func TestAFeeFilledIntoATransactionStampedLaterIsStored(t *testing.T) {
	f := seedBulkFixture(t)
	unknown := f.payment("0x"+strings.Repeat("aa", 32), 1)
	f.write(t, unknown)
	testutil.MustExec(t, f.db, `ALTER TABLE chain_transactions DISABLE TRIGGER chain_transactions_snapshot_guard`)
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions SET created_at = later, updated_at = later, confirmation_calculated_at = later
		  FROM (SELECT clock_timestamp() + interval '1 minute' AS later) AS winner`)
	testutil.MustExec(t, f.db, `ALTER TABLE chain_transactions ENABLE TRIGGER chain_transactions_snapshot_guard`)
	known, raw := unknown, "1"
	known.Fee, known.RawFee = &f.one, &raw
	f.write(t, known)
	var fee string
	if err := f.db.Raw(`SELECT raw_fee FROM chain_transactions WHERE tx_hash = ?`, known.TxHash).Scan(&fee).Error; err != nil || fee != raw {
		t.Fatalf("stored fee %q, %v, want %q", fee, err, raw)
	}
}
