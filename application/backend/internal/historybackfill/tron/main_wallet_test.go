package tron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"errors"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const treasuryAddress = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o"

// No deposit_wallets row, on purpose: the main wallet is wallet_meta's index-0 address.
func seedTronMainWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID) (metaID, walletID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	metaID, walletID = uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, networkID, treasuryAddress)
	mustSeed(t, db, &models.Wallet{
		ID: walletID, Address: treasuryAddress, MetaID: metaID, DerivationIndex: 0,
		DerivationPath: "m/44'/195'/0'/0/0",
	})
	mustSeed(t, db, &models.ChainRuntimeIdentity{
		BlockchainID: networkID, Namespace: "tron", Reference: "2b6653dc",
		ActivatedAt: now, CreatedBy: "main-wallet-test", ChangeReason: "main wallet fixture",
	})
	return metaID, walletID
}

func enrollTronMainWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) historybackfill.ExistingWalletEnrollmentResult {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(EnrollmentPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	result, err := enqueuer.EnqueueExistingWallets(context.Background(), db, []uuid.UUID{networkID}, 10)
	if err != nil {
		t.Fatalf("enroll existing wallets: %v", err)
	}
	return result
}

type treasuryBalance struct {
	Status    string `gorm:"column:history_sync_status"`
	Complete  bool   `gorm:"column:history_complete"`
	Confirmed string `gorm:"column:confirmed"`
	Pending   string `gorm:"column:pending"`
	Count     int64  `gorm:"column:transaction_count"`
}

func readTreasuryBalance(t *testing.T, db *gorm.DB, walletID uuid.UUID) treasuryBalance {
	t.Helper()
	var rows []treasuryBalance
	if err := db.Raw(`
		SELECT COALESCE(history_sync_status, '') AS history_sync_status, history_complete,
		       trim_scale(confirmed_amount)::text AS confirmed,
		       trim_scale(pending_amount)::text AS pending, transaction_count
		FROM wallet_asset_balances WHERE wallet_id = ?
	`, walletID).Scan(&rows).Error; err != nil {
		t.Fatalf("read wallet_asset_balances: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("wallet_asset_balances rows = %d, want 1; more than one means a join fans out", len(rows))
	}
	return rows[0]
}

type treasuryEffects struct {
	Sum        float64 `gorm:"column:sum"`
	Attributed int64   `gorm:"column:attributed"`
}

func sumTreasuryEffects(t *testing.T, db *gorm.DB, networkID uuid.UUID) treasuryEffects {
	t.Helper()
	var effects treasuryEffects
	if err := db.Raw(`
		SELECT COALESCE(SUM(amount), 0)::float8 AS sum,
		       COUNT(*) FILTER (WHERE wallet_id IS NOT NULL) AS attributed
		FROM chain_effects WHERE blockchain_id = ? AND address = ?
	`, networkID, treasuryAddress).Scan(&effects).Error; err != nil {
		t.Fatalf("sum the treasury's effects: %v", err)
	}
	return effects
}

// History imports provisional rows the balance view ignores until the confirmation worker promotes them.
func confirmTronTransactions(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(db, "main-wallet-test-confirmations")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}
	for cycle := 0; cycle < 32; cycle++ {
		err := processor.ProcessNext(context.Background(), networkID, chaintron.Stream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirmation cycle %d: %v", cycle, err)
		}
	}
	t.Fatalf("the confirmation worker did not run out of work in 32 cycles")
}

// Canonical on arrival, as scan.Scanner writes a node batch.
func liveWriteTronTransfer(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	observation chaintron.Observation, eventTime time.Time,
) {
	t.Helper()
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the observation: %v", err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	blockID := seedTronCanonicalBlock(t, db, networkID, int64(observation.BlockNumber), observation.BlockHash, eventTime)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, "tron-node:block:"+observation.BlockHash)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "tron-node",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: []canonical.Transaction{transaction},
	}); err != nil {
		t.Fatalf("write the live batch: %v", err)
	}
}

func blockEnvelope(observation chaintron.Observation, eventTime time.Time) scan.BlockEnvelope[chaintron.Observation] {
	return scan.BlockEnvelope[chaintron.Observation]{
		Position: observation.BlockNumber, Hash: observation.BlockHash, BlockTime: eventTime,
		Observations: []chaintron.Observation{observation},
	}
}

func walkTronHistory(t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID, discovery Discovery, blocks BlockSource) {
	t.Helper()
	worker := newTronConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
	for cycle := 0; cycle < 8; cycle++ {
		if _, err := worker.RunOnce(context.Background()); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
}

// Treasury effects must carry no wallet_id: the sweep credit is posted only where it is NULL.
func TestTheMainWalletIsEnrolledAndWalkedLikeADepositWallet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	metaID, walletID := seedTronMainWallet(t, db, networkID)
	// NextPosition 1001: the frozen boundary must be H = 1000.
	seedTronLiveCheckpoint(t, db, networkID)

	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 1 || result.Remaining != 0 {
		t.Fatalf("first enrollment pass = %+v, want Processed 1 and Remaining 0", result)
	}
	var job struct {
		DepositWalletID *uuid.UUID `gorm:"column:deposit_wallet_id"`
		Status          string     `gorm:"column:status"`
		Boundary        int64      `gorm:"column:boundary"`
		Assets          int64      `gorm:"column:assets"`
		Jobs            int64      `gorm:"column:jobs"`
	}
	readJob := func() {
		t.Helper()
		if err := db.Raw(`
			SELECT job.deposit_wallet_id, job.status,
			       (job.frozen_upper_boundary->>'position')::bigint AS boundary,
			       (SELECT COUNT(*) FROM history_backfill_job_assets snapshot
			         WHERE snapshot.history_backfill_job_id = job.id
			           AND snapshot.deposit_wallet_id IS NULL
			           AND snapshot.chain_asset_id = ?) AS assets,
			       (SELECT COUNT(*) FROM history_backfill_jobs sibling
			         WHERE sibling.wallet_id = job.wallet_id) AS jobs
			FROM history_backfill_jobs job
			WHERE job.wallet_id = ?
		`, assetID, walletID).Scan(&job).Error; err != nil {
			t.Fatalf("read the main wallet's history job: %v", err)
		}
	}
	readJob()
	if job.Jobs != 1 || job.DepositWalletID != nil || job.Status != "pending" {
		t.Fatalf("main wallet job = %+v, want exactly one pending job with no deposit wallet", job)
	}
	if job.Boundary != 1000 {
		t.Fatalf("frozen boundary = %d, want 1000 (the live checkpoint's next_position - 1)", job.Boundary)
	}
	if job.Assets != 1 {
		t.Fatalf("asset snapshot rows for the native asset = %d, want 1 from the revision's manifest", job.Assets)
	}

	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 0 || result.Remaining != 0 {
		t.Fatalf("second enrollment pass = %+v, want nothing processed and nothing remaining", result)
	}
	readJob()
	if job.Jobs != 1 {
		t.Fatalf("history jobs for the main wallet after two passes = %d, want 1", job.Jobs)
	}

	// One send and one deposit, in the newest-first order Tronscan returns.
	eventTime := time.Now().UTC().Add(-time.Hour)
	send := transferAt(800, repeat("80", 32), repeat("e1", 32), treasuryAddress, otherAddress, "2000000")
	deposit := transferAt(900, repeat("90", 32), repeat("e2", 32), otherAddress, treasuryAddress, "5000000")
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900, 800}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		800: blockEnvelope(send, eventTime), 900: blockEnvelope(deposit, eventTime),
	}}
	walkTronHistory(t, db, networkID, assetID, discovery, blocks)

	var meta struct {
		Status      string     `gorm:"column:history_sync_status"`
		CompletedAt *time.Time `gorm:"column:history_sync_completed_at"`
	}
	if err := db.Raw(`SELECT history_sync_status, history_sync_completed_at FROM wallet_meta WHERE id = ?`, metaID).
		Scan(&meta).Error; err != nil {
		t.Fatalf("read wallet_meta: %v", err)
	}
	if meta.Status != "completed" || meta.CompletedAt == nil {
		t.Fatalf("wallet_meta history = %+v, want completed with a completion time", meta)
	}
	// Distinct wrong totals: 3 drops the fee, 5 drops the send, 7 credits the send.
	effects := sumTreasuryEffects(t, db, networkID)
	if effects.Sum != 2.999 {
		t.Fatalf("treasury effects sum to %v TRX, want 2.999 (+5 -2 -0.001)", effects.Sum)
	}
	if effects.Attributed != 0 {
		t.Fatalf("%d treasury effects carry a wallet_id; the sweep credit attribution requires NULL", effects.Attributed)
	}
	confirmTronTransactions(t, db, networkID)
	balance := readTreasuryBalance(t, db, walletID)
	if !balance.Complete || balance.Status != "completed" || balance.Confirmed != "2.999" || balance.Pending != "0" || balance.Count != 2 {
		t.Fatalf("wallet_asset_balances for the treasury = %+v, want complete, 2.999 confirmed over 2 transactions", balance)
	}
	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 0 || result.Remaining != 0 {
		t.Fatalf("enrollment after completion = %+v, want nothing", result)
	}
}

// Distinct wrong totals: 23 never imported the sends, 46+ doubled the credits, 18 dropped the fees.
func TestTheOwnersTreasuryBalanceAfterBackfill(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	_, walletID := seedTronMainWallet(t, db, networkID)
	seedTronLiveCheckpoint(t, db, networkID)
	eventTime := time.Now().UTC().Add(-time.Hour)

	// The live scanner's three credits: 5 + 7 + 11 = 23 TRX.
	credits := []chaintron.Observation{
		transferAt(901, repeat("91", 32), repeat("a1", 32), otherAddress, treasuryAddress, "5000000"),
		transferAt(902, repeat("92", 32), repeat("a2", 32), otherAddress, treasuryAddress, "7000000"),
		transferAt(903, repeat("93", 32), repeat("a3", 32), otherAddress, treasuryAddress, "11000000"),
	}
	for _, credit := range credits {
		liveWriteTronTransfer(t, db, networkID, assetID, credit, eventTime)
	}
	confirmTronTransactions(t, db, networkID)
	before := readTreasuryBalance(t, db, walletID)
	if before.Complete || before.Status != "pending" || before.Confirmed != "23" || before.Count != 3 {
		t.Fatalf("before backfill = %+v, want an incomplete 'pending' history summing the 3 credits to 23", before)
	}

	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 1 {
		t.Fatalf("enrollment = %+v, want the treasury enrolled", result)
	}
	if enrolled := readTreasuryBalance(t, db, walletID); enrolled.Complete {
		t.Fatalf("the view reports the history complete with the job still pending: %+v", enrolled)
	}

	// The same three credits plus two sends live never saw: 2 + 3 TRX, 0.001 fee each.
	sends := []chaintron.Observation{
		transferAt(801, repeat("81", 32), repeat("b1", 32), treasuryAddress, otherAddress, "2000000"),
		transferAt(802, repeat("82", 32), repeat("b2", 32), treasuryAddress, otherAddress, "3000000"),
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	for _, observation := range append(append([]chaintron.Observation(nil), credits...), sends...) {
		blocks.blocks[observation.BlockNumber] = blockEnvelope(observation, eventTime)
	}
	discovery := &stubDiscovery{trx: map[int][]int64{0: {903, 902, 901, 802, 801}}}
	walkTronHistory(t, db, networkID, assetID, discovery, blocks)

	var indexerSightings int64
	if err := db.Raw(`
		SELECT COUNT(DISTINCT event.chain_transaction_id)
		FROM chain_event_observations AS sighting
		JOIN chain_events AS event ON event.id = sighting.chain_event_id
		WHERE sighting.blockchain_id = ? AND sighting.source = 'indexer'
		  AND sighting.block_position BETWEEN 901 AND 903
	`, networkID).Scan(&indexerSightings).Error; err != nil {
		t.Fatalf("count indexer observations: %v", err)
	}
	if indexerSightings != 3 {
		t.Fatalf("history recorded %d indexer sightings of the live-stored credits, want 3; "+
			"fewer means the overlap was never re-presented and the counts below prove nothing", indexerSightings)
	}
	var transactions int64
	if err := db.Raw(`SELECT COUNT(*) FROM chain_transactions WHERE blockchain_id = ?`, networkID).
		Scan(&transactions).Error; err != nil {
		t.Fatalf("count transactions: %v", err)
	}
	if transactions != 5 {
		t.Fatalf("chain_transactions = %d, want 5 (3 credits stored once, 2 sends); 8 means the walk re-created the credits", transactions)
	}
	effects := sumTreasuryEffects(t, db, networkID)
	if effects.Sum != 17.998 {
		t.Fatalf("treasury effects sum to %v TRX, want 17.998 (23 credits - 5 sends - 0.002 fees)", effects.Sum)
	}
	if effects.Attributed != 0 {
		t.Fatalf("%d treasury effects carry a wallet_id, want none", effects.Attributed)
	}
	confirmTronTransactions(t, db, networkID)
	after := readTreasuryBalance(t, db, walletID)
	if !after.Complete || after.Status != "completed" || after.Confirmed != "17.998" || after.Pending != "0" || after.Count != 5 {
		t.Fatalf("after backfill = %+v, want a complete history confirming 17.998 over 5 transactions", after)
	}
}
