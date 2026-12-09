package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func transferBetween(position uint64, hash, parent, txHash, from, to, value string) BlockEnvelope[testObservation] {
	return BlockEnvelope[testObservation]{
		Position: position, Hash: hash, ParentHash: parent,
		BlockTime: time.Unix(int64(position), 0).UTC(),
		Observations: []testObservation{{
			TxHash: txHash, BlockHash: hash, BlockNumber: position, TransactionIndex: 0,
			From: from, To: &to, ValueAtomic: value,
			FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		}},
	}
}

func foreignBlock(position uint64, hash, parent, txHash string) BlockEnvelope[testObservation] {
	return transferBetween(position, hash, parent, txHash, testAddress(7), testAddress(8), "1000000000000000000")
}

type storedRows struct{ Transactions, Events, Effects int64 }

func (f scannerFixture) stored(t *testing.T) storedRows {
	t.Helper()
	var rows storedRows
	for _, count := range []struct {
		model any
		into  *int64
	}{
		{&models.ChainTransaction{}, &rows.Transactions},
		{&models.ChainEvent{}, &rows.Events},
		{&models.ChainEffect{}, &rows.Effects},
	} {
		if err := f.db.Model(count.model).Where("blockchain_id = ?", f.blockchainID).Count(count.into).Error; err != nil {
			t.Fatal(err)
		}
	}
	return rows
}

func (f scannerFixture) effectsAt(t *testing.T, address string) int64 {
	t.Helper()
	var count int64
	if err := f.db.Model(&models.ChainEffect{}).
		Where("blockchain_id = ? AND address = ?", f.blockchainID, address).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func (f scannerFixture) seedWalletMeta(t *testing.T, mainWallet string) uuid.UUID {
	t.Helper()
	metaID := uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, metaID, f.blockchainID)
	if _, err := seedWallet(f.db, metaID, 0, mainWallet); err != nil {
		t.Fatal(err)
	}
	return metaID
}

func seedWallet(db *gorm.DB, metaID uuid.UUID, index uint32, address string) (uuid.UUID, error) {
	wallet := models.Wallet{
		ID: uuid.New(), Address: address, MetaID: metaID, DerivationIndex: index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", index),
	}
	if err := db.Omit(clause.Associations).Create(&wallet).Error; err != nil {
		return uuid.Nil, fmt.Errorf("seed wallet %s: %w", address, err)
	}
	return wallet.ID, nil
}

func seedDepositWallet(db *gorm.DB, blockchainID, metaID uuid.UUID, index uint32, address string) error {
	walletID, err := seedWallet(db, metaID, index, address)
	if err != nil {
		return err
	}
	if err := db.Exec(`
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by) VALUES (?, ?, ?, ?, 'evm', ?, 'active', 'scanner-test')`,
		uuid.New(), blockchainID, walletID, "external-"+walletID.String()[:8], address).Error; err != nil {
		return fmt.Errorf("seed deposit wallet %s: %w", address, err)
	}
	return nil
}

func (f scannerFixture) seedDepositWallet(t *testing.T, metaID uuid.UUID, index uint32, address string) {
	t.Helper()
	if err := seedDepositWallet(f.db, f.blockchainID, metaID, index, address); err != nil {
		t.Fatal(err)
	}
}

func (f scannerFixture) runBlock(t *testing.T, scanner *Scanner[testObservation], block BlockEnvelope[testObservation]) Result {
	t.Helper()
	f.source.setBlock(block)
	f.source.setHeads(block.Position, block.Hash)
	result, err := scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeBlock || result.Position == nil || *result.Position != int64(block.Position) {
		t.Fatalf("RunOnce = %#v, %v; want block %d committed", result, err, block.Position)
	}
	return result
}

// Reorg detection walks parent hashes, so a block with nothing of ours is still anchored.
func TestAForeignBlockStillCommitsAsABlock(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	result := fixture.runBlock(t, fixture.scanner, foreignBlock(2, hash2, testHash(1), testHash(102)))
	if result.Canonical.TransactionsCreated != 0 {
		t.Fatalf("transactions created = %d, want 0", result.Canonical.TransactionsCreated)
	}
	var block models.ChainBlock
	if err := fixture.db.First(&block, "blockchain_id = ? AND position = 2", fixture.blockchainID).Error; err != nil {
		t.Fatalf("block 2 row: %v", err)
	}
	if block.BlockHash == nil || *block.BlockHash != hash2 || block.Status != models.ChainBlockStatusCanonical {
		t.Fatalf("block 2 = %+v, want canonical %s", block, hash2)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.LastBlockID == nil || *checkpoint.LastBlockID != block.ID ||
		checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != hash2 {
		t.Fatalf("checkpoint next=%d last_block_id=%v last_block_hash=%v, want 3 anchored at block 2",
			checkpoint.NextPosition, checkpoint.LastBlockID, checkpoint.LastBlockHash)
	}
	fixture.runBlock(t, fixture.scanner, transferBlock(3, testHash(3), hash2, testHash(103)))
}

func TestAForeignTransactionLeavesNoRows(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.runBlock(t, fixture.scanner, foreignBlock(2, testHash(2), testHash(1), testHash(102)))
	if rows := fixture.stored(t); rows != (storedRows{}) {
		t.Fatalf("stored rows = %+v, want none", rows)
	}
}

func TestADepositToAnIssuedWalletIsStored(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	metaID := fixture.seedWalletMeta(t, testAddress(3))
	deposit := testAddress(9)
	fixture.seedDepositWallet(t, metaID, 1, deposit)

	result := fixture.runBlock(t, fixture.scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(7), deposit, "1000000000000000000"))
	if result.Canonical.TransactionsCreated != 1 || fixture.effectsAt(t, deposit) != 1 {
		t.Fatalf("result = %+v, effects at the wallet = %d; want the deposit stored",
			result.Canonical, fixture.effectsAt(t, deposit))
	}
}

// The envelope names the contract; only a log effect names the wallet.
func TestATokenDepositNamedOnlyInALogIsStored(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	metaID := fixture.seedWalletMeta(t, testAddress(3))
	deposit := testAddress(9)
	fixture.seedDepositWallet(t, metaID, 1, deposit)
	contract := testAddress(0xc0de)
	hash2 := testHash(2)

	result := fixture.runBlock(t, fixture.scanner, BlockEnvelope[testObservation]{
		Position: 2, Hash: hash2, ParentHash: testHash(1), BlockTime: time.Unix(2, 0).UTC(),
		Observations: []testObservation{{
			TxHash: testHash(102), BlockHash: hash2, BlockNumber: 2,
			From: testAddress(7), To: &contract, ValueAtomic: "0", FeeAtomic: "21000000000000",
			Input: "0xa9059cbb", Succeeded: true,
			Logs: []testLogTransfer{{From: testAddress(7), To: deposit, ValueAtomic: "5000000"}},
		}},
	})
	if result.Canonical.TransactionsCreated != 1 {
		t.Fatalf("transactions created = %d, want the token deposit", result.Canonical.TransactionsCreated)
	}
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, testHash(102)).Error; err != nil {
		t.Fatalf("token deposit row: %v", err)
	}
	if transaction.RecipientAddress == nil || *transaction.RecipientAddress != contract {
		t.Fatalf("recipient = %v, want the contract %s: the wallet must be found through the log", transaction.RecipientAddress, contract)
	}
	if fixture.effectsAt(t, deposit) != 1 {
		t.Fatalf("effects at the wallet = %d, want 1", fixture.effectsAt(t, deposit))
	}
}

// Our own sends can show nothing but a fee at a custody address.
func TestATransactionWhereOnlyTheTreasuryPaysTheFeeIsStored(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	// testAddress(1) is the fixture's chain_signer_bindings.main_address.
	result := fixture.runBlock(t, fixture.scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(1), testAddress(8), "0"))
	if result.Canonical.TransactionsCreated != 1 || result.Canonical.EffectsCreated != 1 {
		t.Fatalf("result = %+v, want one transaction with its fee effect", result.Canonical)
	}
	var effect models.ChainEffect
	if err := fixture.db.First(&effect, "blockchain_id = ?", fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	if effect.Address != testAddress(1) || effect.Kind != models.ChainEffectKindFee {
		t.Fatalf("effect = %s/%s, want a fee at the signer", effect.Address, effect.Kind)
	}
}

// A legacy wallets row with no deposit_wallets attachment; the Bitcoin UTXO lane still spends it.
func TestALegacyWalletsRowIsTracked(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	metaID := fixture.seedWalletMeta(t, testAddress(3))
	legacy := testAddress(4)
	if _, err := seedWallet(fixture.db, metaID, 1, legacy); err != nil {
		t.Fatal(err)
	}
	result := fixture.runBlock(t, fixture.scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(7), legacy, "1000000000000000000"))
	if result.Canonical.TransactionsCreated != 1 || fixture.effectsAt(t, legacy) != 1 {
		t.Fatalf("result = %+v, effects at the legacy wallet = %d; want it stored",
			result.Canonical, fixture.effectsAt(t, legacy))
	}
}

func TestTrackingFoldsCaseOnlyUnderAddressCaseInsensitive(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	decoded := testAddress(0xabc)
	mixed := "0x" + strings.ToUpper(decoded[2:])
	fixture.seedWalletMeta(t, mixed)

	result := fixture.runBlock(t, fixture.scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(7), decoded, "1000000000000000000"))
	if result.Canonical.TransactionsCreated != 1 {
		t.Fatalf("case-insensitive mode stored %d transactions, want the treasury credit", result.Canonical.TransactionsCreated)
	}

	config := fixture.config
	config.Owner, config.AddressMode = "scanner-exact", canonical.AddressExact
	exact, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	result = fixture.runBlock(t, exact,
		transferBetween(3, testHash(3), testHash(2), testHash(103), testAddress(7), decoded, "1000000000000000000"))
	if result.Canonical.TransactionsCreated != 0 {
		t.Fatalf("exact mode stored %d transactions, want none: a folded address is a different address", result.Canonical.TransactionsCreated)
	}
}

type hookedDecoder struct {
	inner Decoder[testObservation]
	once  sync.Once
	hook  func()
}

func (d *hookedDecoder) Decode(observation testObservation) (DecodedTransaction, error) {
	d.once.Do(d.hook)
	return d.inner.Decode(observation)
}

// Its history boundary is below this block, so only the live pass can cover it.
func TestAWalletActivatedAfterTheBlockWasFetchedIsStillMatched(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	metaID := fixture.seedWalletMeta(t, testAddress(3))
	deposit := testAddress(9)
	var frozen int64
	decoder := &hookedDecoder{inner: fixture.decoder, hook: func() {
		if err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := seedDepositWallet(tx, fixture.blockchainID, metaID, 1, deposit); err != nil {
				return err
			}
			return tx.Raw(`
				SELECT next_position - 1 FROM chain_sync_checkpoints
				 WHERE blockchain_id = ? AND stream = ? FOR UPDATE
			`, fixture.blockchainID, testStream).Scan(&frozen).Error
		}); err != nil {
			t.Errorf("activate the wallet mid-scan: %v", err)
		}
	}}
	config := fixture.config
	config.Owner = "scanner-hooked"
	scanner, err := NewScanner(fixture.db, fixture.source, decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}

	result := fixture.runBlock(t, scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(7), deposit, "1000000000000000000"))
	if frozen != 1 {
		t.Fatalf("history boundary frozen at %d, want 1: the activation ran before this block committed", frozen)
	}
	if result.Canonical.TransactionsCreated != 1 || fixture.effectsAt(t, deposit) != 1 {
		t.Fatalf("result = %+v, effects at the wallet = %d; want the deposit stored by the live pass",
			result.Canonical, fixture.effectsAt(t, deposit))
	}
}

// Activates a wallet on another connection mid-commit, then waits for it to queue on the lease lock.
type activatingWriter struct {
	inner   Writer
	fixture scannerFixture
	address string
	metaID  uuid.UUID
	done    chan struct{}
	frozen  int64
	err     error
}

func (w *activatingWriter) PersistConflict(ctx context.Context, conflict *canonical.ContentConflictError) error {
	return w.inner.PersistConflict(ctx, conflict)
}

func (w *activatingWriter) WriteTx(ctx context.Context, tx *gorm.DB, batch canonical.Batch) (canonical.Result, error) {
	backend := make(chan int, 1)
	go func() {
		defer close(w.done)
		w.err = w.fixture.db.Transaction(func(atx *gorm.DB) error {
			var pid int
			if err := atx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			backend <- pid
			if err := seedDepositWallet(atx, w.fixture.blockchainID, w.metaID, 1, w.address); err != nil {
				return err
			}
			return atx.Raw(`
				SELECT next_position - 1 FROM chain_sync_checkpoints
				 WHERE blockchain_id = ? AND stream = ? FOR UPDATE
			`, w.fixture.blockchainID, testStream).Scan(&w.frozen).Error
		})
	}()
	var pid int
	select {
	case pid = <-backend:
	case <-w.done:
		return w.inner.WriteTx(ctx, tx, batch)
	case <-time.After(10 * time.Second):
		return canonical.Result{}, errors.New("activation never reached the database")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-w.done:
			return w.inner.WriteTx(ctx, tx, batch)
		default:
		}
		var waiting bool
		if err := tx.Raw(`
			SELECT COALESCE(bool_or(wait_event_type = 'Lock'), false)
			  FROM pg_stat_activity WHERE pid = ?`, pid).Scan(&waiting).Error; err != nil {
			return canonical.Result{}, err
		}
		if waiting {
			return w.inner.WriteTx(ctx, tx, batch)
		}
		if time.Now().After(deadline) {
			return canonical.Result{}, errors.New("activation neither queued behind the lease nor finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The queued activation freezes its boundary on this block, so the history walk covers the deposit.
func TestAnActivationQueuedBehindTheCommitFreezesItsBoundaryOnThisBlock(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	metaID := fixture.seedWalletMeta(t, testAddress(3))
	deposit := testAddress(9)
	writer := &activatingWriter{
		inner: fixture.writer, fixture: fixture, address: deposit, metaID: metaID,
		done: make(chan struct{}),
	}
	scanner := fixture.replacementScanner(t, "scanner-racing", writer)

	result := fixture.runBlock(t, scanner,
		transferBetween(2, testHash(2), testHash(1), testHash(102), testAddress(7), deposit, "1000000000000000000"))
	select {
	case <-writer.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the commit never reached the writer, so no activation raced it")
	}
	if writer.err != nil {
		t.Fatalf("activation: %v", writer.err)
	}
	if result.Canonical.TransactionsCreated != 0 {
		t.Fatalf("the live pass stored %d transactions for a wallet it could not see, want 0", result.Canonical.TransactionsCreated)
	}
	if writer.frozen != 2 {
		t.Fatalf("history boundary frozen at %d, want 2: the block the wallet was invisible for", writer.frozen)
	}
}

func TestFilteringLeavesStoredForeignRowsUntouched(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	var anchor models.ChainBlock
	if err := fixture.db.First(&anchor, "blockchain_id = ? AND position = 1", fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	decoded, err := fixture.decoder.Decode(foreignBlock(1, testHash(1), testHash(0), testHash(101)).Observations[0])
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Unix(1, 0).UTC()
	transaction, err := CanonicalTransaction(decoded, &anchor.ID, &eventTime, "test-rpc:block:"+testHash(1))
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"stream": testStream, "block_position": 1, "block_hash": testHash(1)})
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		_, err := fixture.writer.WriteTx(context.Background(), tx, canonical.Batch{
			BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
			Source: models.ChainEventSourceNode, Provider: "test-rpc",
			Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityFinalized,
			ObservedAt: time.Now().UTC(), ObservationMeta: meta,
			Transactions: []canonical.Transaction{transaction},
		})
		return err
	}); err != nil {
		t.Fatalf("store a foreign transaction the old way: %v", err)
	}
	before := fixture.stored(t)
	if before.Transactions != 1 || before.Effects == 0 {
		t.Fatalf("seeded rows = %+v, want one foreign transaction with effects", before)
	}
	var stamped models.ChainTransaction
	if err := fixture.db.First(&stamped, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, testHash(101)).Error; err != nil {
		t.Fatal(err)
	}

	fixture.runBlock(t, fixture.scanner, foreignBlock(2, testHash(2), testHash(1), testHash(102)))

	if after := fixture.stored(t); after != before {
		t.Fatalf("stored rows changed from %+v to %+v", before, after)
	}
	var kept models.ChainTransaction
	if err := fixture.db.First(&kept, "id = ?", stamped.ID).Error; err != nil {
		t.Fatalf("the old foreign transaction is gone: %v", err)
	}
	if !kept.UpdatedAt.Equal(stamped.UpdatedAt) || kept.State != stamped.State {
		t.Fatalf("the old foreign transaction was rewritten: %s/%s -> %s/%s",
			stamped.State, stamped.UpdatedAt, kept.State, kept.UpdatedAt)
	}
}
