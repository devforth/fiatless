package xrpl

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

type xrplCanonicalCounts struct {
	transactions int64
	events       int64
	effects      int64
	credited     float64
}

// TestLiveAndHistoryImportTheSameLedgerExactlyOnce is XRPL's half of the
// convergence property, which had no test on this chain either (R1).
//
// XRPL has one history stream and it reads whole LEDGERS from rippled with the
// same decoder live scanning uses, so the lanes were said to agree by
// construction. That is a claim about the code; this is evidence from the
// database. A second effect for one Payment doubles the account's credited
// balance, and both rows are individually well formed, so nothing looks wrong
// from any query an operator would think to run.
//
// The overlap is reached the same way as on every other family: a resumed wallet
// freezes a NEW boundary at today's checkpoint, so the range live scanning
// already covered is walked again.
func TestLiveAndHistoryImportTheSameLedgerExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links must exist BEFORE any effect is written, or the credit is
	// dropped and this test would pass having proved nothing.
	activateXRPLWallet(t, db, networkID, depositWalletID)

	const ledgerIndex = 900
	observation := payment(ledgerIndex, otherAddress, walletAddress, 0x31)
	closeTime := time.Now().UTC().Add(-time.Hour)

	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the observation: %v", err)
	}

	// ── The live lane writes it first ───────────────────────────────────────
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	shape, err := scan.CanonicalTransaction(
		decoded, nil, &closeTime, "rippled:ledger:"+observation.LedgerHash)
	if err != nil {
		t.Fatalf("build the live transaction shape: %v", err)
	}
	blockID := seedXRPLCanonicalLedger(
		t, db, networkID, shape.Block.Position, shape.Block.Hash, closeTime)
	liveTransaction, err := scan.CanonicalTransaction(
		decoded, &blockID, &closeTime, "rippled:ledger:"+observation.LedgerHash)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(ctx, canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "rippled",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: []canonical.Transaction{liveTransaction},
	}); err != nil {
		t.Fatalf("write the live batch: %v", err)
	}

	// The EXACT amount, not merely non-zero: the payment fixture moves 1 XRP
	// (a 1,000,000 drop delta on the recipient's account root). A baseline that
	// only rejects zero would accept a decoded amount that is wrong in every way
	// except being non-zero, and then "the counts did not change" would be
	// comparing two wrong numbers.
	live := countXRPLCanonicalRows(t, db, networkID)
	if live.transactions != 1 || live.effects == 0 || live.credited != 1.0 {
		t.Fatalf("the live write produced %+v; the fixture is not a real 1 XRP "+
			"credited Payment, so any convergence conclusion from it would be "+
			"vacuous", live)
	}

	// ── History walks the SAME ledger, through the real adapter and store ───
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{ledgerIndex}}}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		ledgerIndex: {
			Position: ledgerIndex, Hash: observation.LedgerHash, BlockTime: closeTime,
			Observations: []chainxrpl.Observation{observation},
		},
	}}
	worker := newXRPLConvergenceWorker(t, db, networkID, assetID, discovery, ledgers)
	for cycle := 0; cycle < 4; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	// A FETCH is not an IMPORT. adapter.go reads the ledger — which is what
	// appends to ledgers.requested — BEFORE the per-observation address filter,
	// so this check is satisfied by a ledger that was read and discarded. A
	// history lane that imported nothing would pass it, complete the job, and
	// leave the counts untouched, making the comparison below vacuous: the test
	// would prove "at most once" and be unable to distinguish that from NEVER.
	var refetched bool
	for _, position := range ledgers.requested {
		if position == ledgerIndex {
			refetched = true
		}
	}
	if !refetched {
		t.Fatalf("history never re-read ledger %d (requested %v), so this proves "+
			"nothing about convergence", ledgerIndex, ledgers.requested)
	}
	// The load-bearing proof, and NOT a count of indexer events: when dedupe
	// works, history's batch is RECOGNISED as the same event and inserts no new
	// chain_events row, so "an indexer event exists" would fail exactly when
	// convergence succeeds.
	//
	// chain_event_observations is where each SOURCE's sighting is recorded
	// against the one event. Two observations with DIFFERENT sources on a single
	// event is simultaneously proof that history actually presented the
	// transaction and proof that the two lanes collapsed onto one event — which
	// is the whole property. This is the assertion
	// internal/repositories/canonical_evm_convergence_test.go already uses.
	var observations []models.ChainEventObservation
	if err := db.Where("blockchain_id = ?", networkID).
		Order("source").Find(&observations).Error; err != nil {
		t.Fatalf("read chain event observations: %v", err)
	}
	sources := map[models.ChainEventSource]int{}
	events := map[string]struct{}{}
	for _, observation := range observations {
		sources[observation.Source]++
		events[observation.ChainEventID.String()] = struct{}{}
	}
	if sources[models.ChainEventSourceIndexer] == 0 {
		t.Fatalf("history recorded no indexer observation (sources=%v), so it "+
			"imported nothing and the unchanged counts below prove nothing about "+
			"importing the overlap exactly once", sources)
	}
	if sources[models.ChainEventSourceNode] == 0 {
		t.Fatalf("no node observation survived (sources=%v), so the live half is "+
			"not what history converged onto", sources)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed — the history lane did "+
			"not finish, so the overlap was never actually re-imported",
			deposit.HistorySyncStatus)
	}

	after := countXRPLCanonicalRows(t, db, networkID)
	if after != live {
		t.Fatalf("re-importing the overlap changed the canonical rows: %+v -> %+v; "+
			"a second effect for one Payment doubles the account's balance",
			live, after)
	}
}

func activateXRPLWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	job, err := allocations.Claim(
		context.Background(), "xrpl-convergence-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(context.Background(), *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "xrpl_classic",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}
}

// newXRPLConvergenceWorker is newHistoryWorker with the node and the asset under
// the caller's control. The existing helper hardwires an empty node and a random
// asset id, which cannot import anything.
func newXRPLConvergenceWorker(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	discovery Discovery, ledgers LedgerSource,
) *historybackfill.Worker {
	t.Helper()
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	adapter, err := NewAdapter(
		networkID, discovery, ledgers, decoder, Config{FloorLedger: testFloorLedger})
	if err != nil {
		t.Fatalf("compose the adapter: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the adapter: %v", err)
	}
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("compose the page writer: %v", err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatalf("compose the history store: %v", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, historybackfill.DefaultConfig())
	if err != nil {
		t.Fatalf("compose the history worker: %v", err)
	}
	return worker
}

// seedXRPLCanonicalLedger stands in for the live scanner's ledger write. A NODE
// batch must cite an authoritative block row; that asymmetry is what makes this
// an overlap of two lanes rather than one lane run twice.
func seedXRPLCanonicalLedger(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	position int64, hash string, closeTime time.Time,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ledgerHash, when := hash, closeTime
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: id, BlockchainID: networkID, Position: position,
		BlockHash: &ledgerHash, BlockTime: &when,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("seed canonical ledger: %v", err)
	}
	return id
}

func countXRPLCanonicalRows(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) xrplCanonicalCounts {
	t.Helper()
	var counts xrplCanonicalCounts
	for query, target := range map[string]*int64{
		"SELECT COUNT(*) FROM chain_transactions WHERE blockchain_id = ?": &counts.transactions,
		"SELECT COUNT(*) FROM chain_events WHERE blockchain_id = ?":       &counts.events,
		"SELECT COUNT(*) FROM chain_effects WHERE blockchain_id = ?":      &counts.effects,
	} {
		if err := db.Raw(query, networkID).Scan(target).Error; err != nil {
			t.Fatalf("count canonical rows: %v", err)
		}
	}
	// The summed amount, not only the row count: two effects each carrying half
	// the value would keep a count honest and the balance wrong.
	if err := db.Raw(`
		SELECT COALESCE(SUM(amount), 0)::float8
		FROM chain_effects WHERE blockchain_id = ? AND address = ?
	`, networkID, walletAddress).Scan(&counts.credited).Error; err != nil {
		t.Fatalf("sum the wallet credit: %v", err)
	}
	return counts
}
