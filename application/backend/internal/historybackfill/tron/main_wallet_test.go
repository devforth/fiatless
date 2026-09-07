package tron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"errors"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// treasuryAddress is the owner's Tron Nile treasury, the address these tests
// exist for. It is the index-0 derivation wallet_meta names and it is NOT a
// deposit wallet: until migration 17 nothing enrolled it, so its ledger was
// the 138 transactions it shared with the one deposit wallet, out of 538, and
// the console summed them to 37,909 TRX on an address holding 5,625.
const treasuryAddress = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o"

// seedTronMainWallet is the custody root a real Init writes: wallet_meta
// naming the index-0 address, that address's wallets row, and the runtime
// identity the balance view joins. No deposit_wallets row, on purpose.
func seedTronMainWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID) (metaID, walletID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	metaID, walletID = uuid.New(), uuid.New()
	mustSeed(t, db, &models.WalletMeta{ID: metaID, MainWallet: treasuryAddress, BlockchainID: networkID})
	mustSeed(t, db, &models.Wallet{
		ID: walletID, Address: treasuryAddress, MetaID: metaID, Index: 0,
		DerivationPath: "m/44'/195'/0'/0/0",
	})
	mustSeed(t, db, &models.ChainRuntimeIdentity{
		BlockchainID: networkID, Namespace: "tron", Reference: "2b6653dc",
		ActivatedAt: now, CreatedBy: "main-wallet-test", ChangeReason: "main wallet fixture",
		CreatedAt: now,
	})
	return metaID, walletID
}

func enrollTronMainWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) historybackfill.ExistingWalletEnrollmentResult {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5))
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

// readTreasuryBalance is what the console's balances endpoint projects for
// the treasury.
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

// confirmTronTransactions is the confirmation worker, run to exhaustion: the
// checkpoint is 1000 and the policy requires one confirmation, so every
// transaction below it confirms and its events are promoted to canonical.
// History imports at 'observed'/'provisional' and the view counts nothing
// until this has run, which is also the order of events on the owner's stack.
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

// liveWriteTronTransfer is the live scanner's write of one transfer: a node
// batch citing the block row, canonical on arrival as scan.Scanner writes it,
// through the same canonical writer.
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

// TestTheMainWalletIsEnrolledAndWalkedLikeADepositWallet is migration 17's
// lane assertion: the treasury, which no deposit_wallets row describes, gets a
// history job at a boundary frozen under the live checkpoint lock, is walked by
// the same adapter and store a deposit wallet is, and lands at 'completed' on
// its own wallet_meta row -- once, however many enrollment passes run.
//
// Its effects must NOT be attributed to a wallet: the confirmation worker
// posts a sweep's treasury credit only where effect.wallet_id IS NULL, so a
// treasury effect carrying a wallet_id is a sweep whose principal is silently
// dropped from the project's ledger.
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
		ProjectID       *uuid.UUID `gorm:"column:project_id"`
		Status          string     `gorm:"column:status"`
		Boundary        int64      `gorm:"column:boundary"`
		Assets          int64      `gorm:"column:assets"`
		Jobs            int64      `gorm:"column:jobs"`
	}
	readJob := func() {
		t.Helper()
		if err := db.Raw(`
			SELECT job.deposit_wallet_id, job.project_id, job.status,
			       (job.frozen_upper_boundary->>'position')::bigint AS boundary,
			       (SELECT COUNT(*) FROM history_backfill_job_assets snapshot
			         WHERE snapshot.history_backfill_job_id = job.id
			           AND snapshot.deposit_wallet_id IS NULL
			           AND snapshot.chain_asset_id = ?) AS assets,
			       (SELECT COUNT(*) FROM history_backfill_jobs sibling
			         WHERE sibling.wallet_id = job.wallet_id AND sibling.job_protocol = 1) AS jobs
			FROM history_backfill_jobs job
			WHERE job.wallet_id = ? AND job.job_protocol = 1
		`, assetID, walletID).Scan(&job).Error; err != nil {
			t.Fatalf("read the main wallet's history job: %v", err)
		}
	}
	readJob()
	if job.Jobs != 1 || job.DepositWalletID != nil || job.ProjectID != nil || job.Status != "pending" {
		t.Fatalf("main wallet job = %+v, want exactly one pending job with no deposit wallet and no project", job)
	}
	// At or above the live checkpoint's last scanned position (1000), and
	// exactly H: history owns <= H, live owns H+1 on, and nothing in between.
	if job.Boundary != 1000 {
		t.Fatalf("frozen boundary = %d, want 1000 (the live checkpoint's next_position - 1)", job.Boundary)
	}
	if job.Assets != 1 {
		t.Fatalf("asset snapshot rows for the native asset = %d, want 1 from the revision's manifest", job.Assets)
	}

	// A second pass finds the job alive and enrolls nothing: the treasury cannot
	// be double-counted by being walked twice at once.
	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 0 || result.Remaining != 0 {
		t.Fatalf("second enrollment pass = %+v, want nothing processed and nothing remaining", result)
	}
	readJob()
	if job.Jobs != 1 {
		t.Fatalf("history jobs for the main wallet after two passes = %d, want 1", job.Jobs)
	}

	// One send and one deposit, in the newest-first order Tronscan returns.
	eventTime := time.Now().UTC().Add(-time.Hour)
	send := transferAt(800, "0x"+repeat("80", 32), "0x"+repeat("e1", 32), treasuryAddress, otherAddress, "2000000")
	deposit := transferAt(900, "0x"+repeat("90", 32), "0x"+repeat("e2", 32), otherAddress, treasuryAddress, "5000000")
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
	// +5 deposit, -2 send, -0.001 fee on the send: 2.999. 3 means the send's fee
	// was dropped, 5 means the send was, 7 means the send was credited.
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

// TestTheOwnersTreasuryBalanceAfterBackfill is the owner's numbers as a
// regression. The live scanner stored the treasury's credits (deposits it
// shares with a deposit wallet) and none of its earlier sends, and the console
// summed the credits into a balance. Backfilling the treasury's own history
// adds the sends without re-adding the credits it walks over, and the view
// says the sum is complete only once the job is.
//
// Every wrong outcome has its own total: 23 means the sends were never
// imported, 46 or more means the credits were doubled, 18 means the sends'
// fees were dropped; 17.998 is the ledger.
func TestTheOwnersTreasuryBalanceAfterBackfill(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	_, walletID := seedTronMainWallet(t, db, networkID)
	seedTronLiveCheckpoint(t, db, networkID)
	eventTime := time.Now().UTC().Add(-time.Hour)

	// The live scanner's three credits: 5 + 7 + 11 = 23 TRX.
	credits := []chaintron.Observation{
		transferAt(901, "0x"+repeat("91", 32), "0x"+repeat("a1", 32), otherAddress, treasuryAddress, "5000000"),
		transferAt(902, "0x"+repeat("92", 32), "0x"+repeat("a2", 32), otherAddress, treasuryAddress, "7000000"),
		transferAt(903, "0x"+repeat("93", 32), "0x"+repeat("a3", 32), otherAddress, treasuryAddress, "11000000"),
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

	// The treasury's own history: the same three credits, which the live scanner
	// already stored, and two sends it never saw: 2 + 3 TRX plus 0.001 fee each.
	sends := []chaintron.Observation{
		transferAt(801, "0x"+repeat("81", 32), "0x"+repeat("b1", 32), treasuryAddress, otherAddress, "2000000"),
		transferAt(802, "0x"+repeat("82", 32), "0x"+repeat("b2", 32), treasuryAddress, otherAddress, "3000000"),
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	for _, observation := range append(append([]chaintron.Observation(nil), credits...), sends...) {
		blocks.blocks[observation.BlockNumber] = blockEnvelope(observation, eventTime)
	}
	discovery := &stubDiscovery{trx: map[int][]int64{0: {903, 902, 901, 802, 801}}}
	walkTronHistory(t, db, networkID, assetID, discovery, blocks)

	// The credits were presented again -- the dedupe seam was reached.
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
