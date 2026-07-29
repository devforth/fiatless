package bitcoin

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestHistoryLeavesABlockTheLiveScannerOwnsAlone is the live/history OVERLAP
// case at the level where the two lanes actually meet: one block row.
//
// The two lanes import the same block by design. History walks backwards from a
// frozen boundary while live owns everything above it, and the boundary is a
// height, so the block at that height is written by whichever arrives first.
// They do not write the same thing: the live scanner's row carries the finality
// the confirmation worker has promoted it to, and history writes `provisional`
// because it promotes nothing.
//
// So a history page that overwrote the row would demote a finalized block to
// provisional, and every confirmation decision downstream reads finality. That
// is the property this test proves: making recordBlocks' ON CONFLICT overwrite
// finality fails it.
//
// SCOPE. recordBlocks also fills chain_transactions.inclusion_block_id only when
// it is NULL, so a transaction the scanner already anchored keeps the scanner's
// block. That guard is NOT proved here and cannot be through this path: the
// unique index admits one row per (position, hash), so history's UPDATE would
// repoint the transaction onto the very row it already names and the outcome is
// identical either way. Removing the guard leaves this test passing. What the
// anchor assertion below does establish is that the imported transaction ends up
// on the live scanner's block and that history did not create a second row at
// that height.
func TestHistoryLeavesABlockTheLiveScannerOwnsAlone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	const overlapPosition = 900
	// The live scanner got here first: canonical AND finalized, which is a state
	// history can never produce.
	liveBlockID := seedLiveBlock(t, db, networkID, overlapPosition)

	discovery := &stubDiscovery{
		claimed: 1, tip: 2000,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(1), Height: overlapPosition, Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		overlapPosition: blockWith(overlapPosition, deposit(overlapPosition, 1, 700_000)),
	}}

	activateDepositWallet(t, db, networkID, depositWalletID)
	ingester, err := bitcoinutxo.NewIngester(
		db, networkID, &chaincfg.TestNet3Params, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("compose the UTXO ingester: %v", err)
	}
	advanceUTXOCursor(t, db, networkID, 1001)

	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	ctx := context.Background()
	for delivery := 0; delivery < 5; delivery++ {
		processed, runErr := worker.RunOnce(ctx)
		if runErr != nil {
			t.Fatalf("history delivery %d: %v", delivery, runErr)
		}
		if !processed {
			break
		}
	}
	if _, err := ingester.RunOnce(ctx); err != nil {
		t.Fatalf("ingest the imported history: %v", err)
	}

	// One block row at that height, still the live scanner's, still finalized.
	var block struct {
		ID       uuid.UUID `gorm:"column:id"`
		Finality string    `gorm:"column:finality"`
		Rows     int64     `gorm:"column:rows"`
	}
	if err := db.Raw(`
		SELECT id, finality,
		       (SELECT count(*) FROM chain_blocks
		         WHERE blockchain_id = ? AND position = ?) AS rows
		  FROM chain_blocks
		 WHERE blockchain_id = ? AND position = ?
		 ORDER BY created_at LIMIT 1
	`, networkID, overlapPosition, networkID, overlapPosition).Scan(&block).Error; err != nil {
		t.Fatalf("read the overlapped block: %v", err)
	}
	if block.Rows != 1 {
		t.Fatalf("height %d carries %d block rows, want the one the scanner wrote",
			overlapPosition, block.Rows)
	}
	if block.ID != liveBlockID {
		t.Fatalf("the block at %d is %s, want the live scanner's %s: history replaced "+
			"a row it has no standing to own", overlapPosition, block.ID, liveBlockID)
	}
	if block.Finality != "finalized" {
		t.Fatalf("the live scanner's finalized block came back %q; history promotes "+
			"nothing and must demote nothing, and every confirmation decision "+
			"downstream reads this column", block.Finality)
	}

	// And the imported transaction is anchored to that same block, not to a
	// second row history invented for the same height.
	var anchored uuid.UUID
	if err := db.Raw(`
		SELECT inclusion_block_id FROM chain_transactions
		 WHERE blockchain_id = ? AND inclusion_position = ?
		 LIMIT 1`, networkID, overlapPosition).Row().Scan(&anchored); err != nil {
		t.Fatalf("read the imported transaction's anchor: %v", err)
	}
	if anchored != liveBlockID {
		t.Fatalf("the transaction is anchored to %s, want the live block %s",
			anchored, liveBlockID)
	}

	// And the MONEY. Everything above is about which block row owns the height;
	// none of it would notice a second credit for the same output, which is the
	// failure an operator would actually feel. The amount is summed as well as
	// counted, because two effects each carrying half the value keep a count
	// honest and the balance wrong.
	var credit struct {
		Effects int64   `gorm:"column:effects"`
		Amount  float64 `gorm:"column:amount"`
	}
	if err := db.Raw(`
		SELECT count(*) AS effects, COALESCE(SUM(amount), 0)::float8 AS amount
		  FROM chain_effects
		 WHERE blockchain_id = ? AND address = ?
	`, networkID, walletAddress).Scan(&credit).Error; err != nil {
		t.Fatalf("read the wallet's credited effects: %v", err)
	}
	if credit.Effects != 1 {
		t.Fatalf("the wallet carries %d effects for one 700,000 sat output, want 1: "+
			"a second effect for one movement doubles the balance", credit.Effects)
	}
	if credit.Amount != 0.007 {
		t.Fatalf("credited %v BTC, want exactly 0.007 for 700,000 sat", credit.Amount)
	}
}

// seedLiveBlock writes the row a live scanner leaves behind: canonical and
// promoted past provisional, which history by contract never writes.
func seedLiveBlock(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, position uint64,
) uuid.UUID {
	t.Helper()
	blockID := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', 'finalized', now(), now())`,
		blockID, networkID, position,
		"0x"+testHash(byte(position)), "0x"+testHash(byte(position-1)),
		time.Unix(1700000000, 0).UTC()).Error; err != nil {
		t.Fatalf("seed the live scanner's block: %v", err)
	}
	return blockID
}

// activateDepositWallet runs the real allocation so the wallet's history job is
// enqueued by the production hook rather than written by hand.
func activateDepositWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the Bitcoin history activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	ctx := context.Background()
	job, err := allocations.Claim(ctx, "overlap-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "bech32",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}
}
