package canonical_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type canonicalHistoryPageFixture struct {
	db      *gorm.DB
	network canonicaltest.Network
	wallet  canonicaltest.Wallet
	job     *historybackfill.Job
	store   *historybackfill.SQLStore
}

func newCanonicalHistoryPageFixture(t *testing.T) canonicalHistoryPageFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "canonical-history-page")
	address := "0x" + strings.Repeat("aa", 20)
	wallet := network.SeedWallet(t, address, true)
	var deposit models.DepositWallet
	if err := db.Where("wallet_id = ?", wallet.WalletID).First(&deposit).Error; err != nil {
		t.Fatalf("load canonical history deposit wallet: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	// The live checkpoint a page is fenced on; its block 100 is the network's canonical block.
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag
		) VALUES (?, ?, 'live:evm:canonical:v1', 101, ?, 1, 1, 100, ?, now(), now(), false, 0)`,
		uuid.New(), network.BlockchainID, network.BlockHash, network.BlockHash)
	jobID := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		job := models.HistoryBackfillJob{
			ID: jobID, WalletID: wallet.WalletID,
			BlockchainID: network.BlockchainID, DepositWalletID: &deposit.ID,
			Provider: "etherscan_v2", Stream: "evm_txlist", Generation: 1,
			FrozenUpperBoundary: datatypes.JSON([]byte(
				`{"position":100,"block_hash":"historical-boundary","checkpoint_stream":"live:evm:canonical:v1"}`)),
			OpaqueCursor:      datatypes.JSON([]byte(`{}`)),
			AllowlistRevision: 1, Status: models.HistoryBackfillJobStatusPending,
			MaxAttempts: 10, NextAttemptAt: &now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&job).Error; err != nil {
			return err
		}
		return tx.Omit(clause.Associations).Create(&models.HistoryBackfillJobAsset{
			HistoryBackfillJobID: jobID, DepositWalletID: deposit.ID,
			BlockchainID: network.BlockchainID, ChainAssetID: network.AssetID,
		}).Error
	}); err != nil {
		t.Fatalf("seed canonical history job: %v", err)
	}

	canonicalWriter, err := canonical.NewWriter(db,
		canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(canonicalWriter)
	if err != nil {
		t.Fatal(err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.Claim(context.Background(), "canonical-history-page-test", []historybackfill.AdapterKey{{
		BlockchainID: network.BlockchainID, Provider: "etherscan_v2", Stream: "evm_txlist",
	}}, time.Minute)
	if err != nil {
		t.Fatalf("claim canonical history job: %v", err)
	}
	return canonicalHistoryPageFixture{db: db, network: network, wallet: wallet, job: job, store: store}
}

func (fixture canonicalHistoryPageFixture) batch(t *testing.T, atomic string) canonical.Batch {
	t.Helper()
	from := "0x" + strings.Repeat("bb", 20)
	batch := fixture.network.TransferBatch(t, "ca", 4, from, fixture.wallet.Address, atomic)
	batch.Source = models.ChainEventSourceIndexer
	batch.Provider = fixture.job.Provider
	batch.Status = models.ChainEventStatusObserved
	batch.Finality = models.ChainFinalityProvisional
	batch.ObservationMeta = []byte(`{"stream":"evm_txlist","page":1}`)
	batch.Transactions[0].Block.ID = nil
	return batch
}

func assertHistoryCursor(t *testing.T, db *gorm.DB, jobID uuid.UUID, want string) {
	t.Helper()
	var persisted models.HistoryBackfillJob
	if err := db.First(&persisted, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	compact := strings.ReplaceAll(string(persisted.OpaqueCursor), " ", "")
	if compact != want {
		t.Fatalf("history cursor = %s, want %s", persisted.OpaqueCursor, want)
	}
}

func (fixture *canonicalHistoryPageFixture) nextDelivery(t *testing.T) {
	t.Helper()
	if err := fixture.store.Yield(context.Background(), *fixture.job); err != nil {
		t.Fatalf("yield canonical history page delivery: %v", err)
	}
	job, err := fixture.store.Claim(context.Background(), "canonical-history-page-test", []historybackfill.AdapterKey{{
		BlockchainID: fixture.network.BlockchainID,
		Provider:     fixture.job.Provider,
		Stream:       fixture.job.Stream,
	}}, time.Minute)
	if err != nil {
		t.Fatalf("claim next canonical history page delivery: %v", err)
	}
	fixture.job = job
}

func TestCanonicalHistoryPageWriterAtomicReplayIdentityAndConflict(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalHistoryPageFixture(t)

	emptyCursor := []byte(`{"page":0}`)
	empty := canonical.Batch{
		BlockchainID: fixture.network.BlockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceIndexer, Provider: fixture.job.Provider,
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservationMeta: []byte(`{"empty":true}`), Transactions: []canonical.Transaction{},
	}
	if err := fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: emptyCursor, Payload: empty,
	}); err != nil {
		t.Fatalf("commit empty canonical history page: %v", err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":0}`)
	fixture.nextDelivery(t)

	wrongCursor := []byte(`{"page":"wrong-type"}`)
	err := fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: wrongCursor, Payload: &empty,
	})
	if !errors.Is(err, historybackfill.ErrInvalidPage) {
		t.Fatalf("pointer payload error = %v, want ErrInvalidPage", err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":0}`)

	wrongIdentity := fixture.batch(t, "2000000000000000000")
	wrongIdentity.BlockchainID = uuid.New()
	err = fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: []byte(`{"page":"wrong-network"}`), Payload: wrongIdentity,
	})
	if !errors.Is(err, historybackfill.ErrInvalidPage) {
		t.Fatalf("wrong network payload error = %v, want ErrInvalidPage", err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":0}`)
	var prematureEvents int64
	if err := fixture.db.Model(&models.ChainEvent{}).
		Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&prematureEvents).Error; err != nil {
		t.Fatal(err)
	}
	if prematureEvents != 0 {
		t.Fatalf("rejected history payload persisted %d events", prematureEvents)
	}

	pageOneCursor := []byte(`{"page":1}`)
	incumbent := fixture.batch(t, "2000000000000000000")
	if err := fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: pageOneCursor, Payload: incumbent,
	}); err != nil {
		t.Fatalf("commit canonical history page: %v", err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":1}`)
	fixture.nextDelivery(t)

	var eventCount, effectCount, observationCount, visibilityCount int64
	if err := fixture.db.Model(&models.ChainEvent{}).Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&eventCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Model(&models.ChainEffect{}).Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&effectCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Model(&models.ChainEventObservation{}).Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&observationCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Model(&models.LedgerChainTransactionRole{}).Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&visibilityCount).Error; err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 || effectCount != 2 || observationCount != 1 || visibilityCount != 1 {
		t.Fatalf("canonical history rows event=%d effects=%d observations=%d visibility=%d",
			eventCount, effectCount, observationCount, visibilityCount)
	}

	pageTwoCursor := []byte(`{"page":2}`)
	replay := fixture.batch(t, "2000000000000000000")
	if err := fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: pageTwoCursor, Payload: replay,
	}); err != nil {
		t.Fatalf("commit exact canonical history replay: %v", err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":2}`)
	fixture.nextDelivery(t)
	if err := fixture.db.Model(&models.ChainEffect{}).Where("blockchain_id = ?", fixture.network.BlockchainID).Count(&effectCount).Error; err != nil {
		t.Fatal(err)
	}
	if effectCount != 2 {
		t.Fatalf("exact replay duplicated effects: %d", effectCount)
	}

	conflicting := fixture.batch(t, "9000000000000000000")
	err = fixture.store.CommitPage(context.Background(), *fixture.job, historybackfill.Page{
		OpaqueCursor: []byte(`{"page":3}`), Payload: conflicting,
	})
	var conflict *canonical.ContentConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, canonical.ErrContentConflict) || !conflict.Persisted {
		t.Fatalf("history canonical conflict = %#v, %v", conflict, err)
	}
	assertHistoryCursor(t, fixture.db, fixture.job.ID, `{"page":2}`)
	var credit models.ChainEffect
	if err := fixture.db.Where("blockchain_id = ? AND amount > 0", fixture.network.BlockchainID).
		First(&credit).Error; err != nil {
		t.Fatal(err)
	}
	if credit.RawAmount != "2000000000000000000" || credit.Amount.String() != "2" {
		t.Fatalf("conflicting page changed incumbent effect: %#v", credit)
	}
	var conflicts []models.ChainIngestConflict
	if err := fixture.db.Where("blockchain_id = ?", fixture.network.BlockchainID).Find(&conflicts).Error; err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("durable history conflict evidence = %#v", conflicts)
	}
}
