package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Blocks from..to of the chain whose block n hashes testHash(n). jsonb_populate_record drops a key the table lacks, so
// the seed outlives a column a later migration drops (finality).
func seedChain(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, from, to int64) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks
		SELECT (jsonb_populate_record(NULL::chain_blocks, jsonb_build_object(
		       'id', gen_random_uuid(), 'blockchain_id', ?::uuid, 'position', position,
		       'block_hash', '0x' || lpad(to_hex(position), 64, '0'),
		       'parent_hash', '0x' || lpad(to_hex(position - 1), 64, '0'),
		       'block_time', to_timestamp(position), 'status', 'canonical', 'finality', 'provisional',
		       'metadata', '{}'::jsonb, 'created_at', now(), 'updated_at', now()))).*
		  FROM generate_series(?::bigint, ?::bigint) AS position`, blockchainID, from, to)
}

// The checkpoint as a scanner leaves it after block last, with no safe or finalized tag bound.
func advanceCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, last int64) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = block.position + 1, last_block_id = block.id, last_block_hash = block.block_hash,
		       version = checkpoint.version + 1, observed_position = block.position, observed_hash = block.block_hash,
		       safe_position = NULL, safe_hash = NULL, finalized_position = NULL, finalized_hash = NULL,
		       node_heads_observed_at = now(), scanner_stale = false, scanner_lag = 0
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND block.blockchain_id = checkpoint.blockchain_id
		   AND block.position = ? AND block.status = 'canonical'`, blockchainID, last)
}

func heldPositions(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) []int64 {
	t.Helper()
	var positions []int64
	if err := db.Raw(`SELECT position FROM chain_blocks WHERE blockchain_id = ? ORDER BY position, block_hash`,
		blockchainID).Scan(&positions).Error; err != nil {
		t.Fatal(err)
	}
	return positions
}

func blockID(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		blockchainID, position).Row().Scan(&id); err != nil || id == uuid.Nil {
		t.Fatalf("block %d: %v", position, err)
	}
	return id
}

func smallBatches(f scannerFixture) *Retention {
	retention := NewRetention(f.db, f.blockchainID, testStream, f.config.MaxReorgDepth)
	retention.batch, retention.pause, retention.sweep = 50, 0, 2
	return retention
}

// Names the network's blocks that match where by a key from a table the schema gains later, as a stored row does.
func nameBlocks(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, where string) {
	t.Helper()
	testutil.MustExec(t, db, `CREATE TABLE IF NOT EXISTS later_proofs (block_id uuid NOT NULL REFERENCES chain_blocks (id))`)
	testutil.MustExec(t, db, `INSERT INTO later_proofs SELECT id FROM chain_blocks WHERE blockchain_id = ? AND `+where,
		blockchainID)
}

// The batches among statements: each takes its candidates FOR UPDATE, passing by what another transaction holds.
func batchesIn(statements []string) int {
	batches := 0
	for _, statement := range statements {
		if strings.Contains(statement, "SKIP LOCKED") {
			batches++
		}
	}
	return batches
}

type retentionCursor struct {
	ExaminedPosition int64  `gorm:"column:examined_position"`
	ExaminedHash     string `gorm:"column:examined_hash"`
	SweptPosition    int64  `gorm:"column:swept_position"`
	Kept             int64  `gorm:"column:kept"`
}

func storedCursor(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) retentionCursor {
	t.Helper()
	var cursor retentionCursor
	if err := db.Raw(`SELECT examined_position, examined_hash, swept_position, kept FROM chain_blocks_retention_cursors
		WHERE blockchain_id = ?`, blockchainID).Scan(&cursor).Error; err != nil {
		t.Fatal(err)
	}
	return cursor
}

func countBlocks(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var held int64
	if err := db.Raw(`SELECT count(*) FROM chain_blocks WHERE blockchain_id = ?`, blockchainID).Scan(&held).Error; err != nil {
		t.Fatal(err)
	}
	return held
}

func TestTheWindowIsTwiceTheRewindPlusTheConfirmationsAndNeverBelow256(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		depth         uint64
		confirmations int64
		want          int64
	}{{5, 2, 256}, {1, 0, 256}, {128, 12, 280}, {200, 1, 402}, {64, -3, 256}, {100_000, 10_000, 220_000}} {
		if got := retentionWindow(test.depth, test.confirmations); got != test.want {
			t.Errorf("retentionWindow(%d, %d) = %d, want %d", test.depth, test.confirmations, got, test.want)
		}
	}
}

// The fixture confirms in one block: a rewind of 200 keeps 2 x (200 + 1) blocks. The oldest block stays as the witness
// a node far behind is read against.
func TestAPruneKeepsTheWindowWholeAndTheOldestBlock(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 200, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 1000)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 1000)

	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Window != 402 || pruned.Floor != 599 || pruned.Deleted != 597 || pruned.Held != 403 ||
		pruned.Referenced != 0 || pruned.More || pruned.Paused {
		t.Fatalf("prune = %+v, want window 402 from 599, 597 deleted, 403 held", pruned)
	}
	held := heldPositions(t, fixture.db, fixture.blockchainID)
	if len(held) != 403 || held[0] != 1 || held[1] != 599 || held[len(held)-1] != 1000 {
		t.Fatalf("held %d blocks from %v to %v, want 1 then 599..1000", len(held), held[:2], held[len(held)-1])
	}
	if Retained()[fixture.blockchainID] != (RetainedBlocks{Window: 402, Held: 403}) {
		t.Fatalf("the metrics read %+v", Retained()[fixture.blockchainID])
	}
	again, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || again.Deleted != 0 || again.Held != 403 {
		t.Fatalf("a second prune = %+v, %v; want nothing more deleted", again, err)
	}
}

// The safe and finalized tags read their own blocks (boundTags, the EVM treasury's finalized read), and a stalled
// tag moves forward through every block above it: all of them stay.
func TestAPruneKeepsEveryBlockFromTheSafeAndFinalizedTagsUp(t *testing.T) {
	t.Parallel()
	for name, tag := range map[string]string{"safe": "safe", "finalized": "finalized"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newScannerFixture(t, 4, nil)
			seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
			advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
			testutil.MustExec(t, fixture.db, fmt.Sprintf(`UPDATE chain_sync_checkpoints
				SET safe_position = 100, safe_hash = 'h', finalized_position = CASE WHEN '%[1]s' = 'finalized' THEN 100 END,
				    finalized_hash = CASE WHEN '%[1]s' = 'finalized' THEN 'h' END
				WHERE blockchain_id = ?`, tag), fixture.blockchainID)
			pruned, err := smallBatches(fixture).Prune(context.Background())
			if err != nil || pruned.Floor != 100 || pruned.Deleted != 98 || pruned.Held != 502 {
				t.Fatalf("prune = %+v, %v; want everything from the %s tag at 100 kept", pruned, err, tag)
			}
		})
	}
}

// A second network's blocks at the same positions are never another network's to prune.
func TestAPruneNeverTouchesAnotherNetwork(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	other, chain := uuid.New(), uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		SELECT ?, 'another-' || code, name, symbol, native_coin_id, true FROM chains
		 WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, chain, fixture.blockchainID)
	testutil.MustExec(t, fixture.db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		SELECT ?, ?, 'another network', symbol, network FROM blockchains WHERE id = ?`, other, chain, fixture.blockchainID)
	seedChain(t, fixture.db, other, 1, 600)

	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || pruned.Deleted != 343 {
		t.Fatalf("prune = %+v, %v; want 343 of its own blocks deleted", pruned, err)
	}
	if held := heldPositions(t, fixture.db, other); len(held) != 600 {
		t.Fatalf("the other network holds %d blocks after this one's prune, want all 600", len(held))
	}
	if untouched, err := NewRetention(fixture.db, other, testStream, 4).Prune(context.Background()); err != nil ||
		untouched != (Pruned{}) {
		t.Fatalf("a network with no checkpoint pruned %+v, %v", untouched, err)
	}
}

// Every key to chain_blocks, a table the schema gains later included, and each reader that names a block by its
// position and hash keeps its block; the unnamed blocks around it go in the same batches.
func TestAPruneKeepsEveryBlockAStoredRowNames(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	db := fixture.db
	// Tables the schema gains later: a key on the id, and one on the id and the network.
	testutil.MustExec(t, db, `CREATE TABLE later_proofs (block_id uuid NOT NULL REFERENCES chain_blocks (id))`)
	testutil.MustExec(t, db, `CREATE TABLE later_cases (id uuid, blockchain_id uuid,
		FOREIGN KEY (id, blockchain_id) REFERENCES chain_blocks (id, blockchain_id))`)
	testutil.MustExec(t, db, `INSERT INTO later_proofs VALUES (?)`, blockID(t, db, fixture.blockchainID, 10))
	testutil.MustExec(t, db, `INSERT INTO later_cases VALUES (?, ?)`,
		blockID(t, db, fixture.blockchainID, 20), fixture.blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance)
		VALUES (?, ?, 30, ?, 'node', 0)`, fixture.blockchainID, fixture.assetID, testHash(30))
	wallet := testutil.SeedDepositWallet(t, db, fixture.blockchainID, "retention-"+fixture.blockchainID.String())
	testutil.MustExec(t, db, `
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash,
		                                   chain_balance, ledger_balance, delta)
		VALUES (?, ?, ?, 'deposit_gap', 40, ?, 1, 0, 1)`, fixture.blockchainID, wallet, fixture.assetID, testHash(40))
	testutil.MustExec(t, db, `
		INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position,
		                                      block_hash, balance, earlier_from_position, earlier_to_position,
		                                      earlier_block_hash, earlier_balance)
		VALUES (?, ?, ?, 0, 60, ?, 1, 0, 50, ?, 1)`, wallet, fixture.assetID, fixture.blockchainID, testHash(60), testHash(50))

	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil {
		t.Fatalf("prune with named blocks: %v", err)
	}
	held := heldPositions(t, db, fixture.blockchainID)
	want := []int64{1, 10, 20, 30, 40, 50, 60}
	if pruned.Referenced != 6 || pruned.Deleted != 343-6 || len(held) != 256+len(want) ||
		fmt.Sprint(held[:len(want)]) != fmt.Sprint(want) || held[len(want)] != 345 {
		t.Fatalf("prune = %+v, held %v...; want %v kept below the window from 345", pruned, held[:min(10, len(held))],
			want)
	}
}

// A second prune reads the blocks that crossed the floor since the first and a slice of those the first kept, never
// every kept block again: 350 named blocks, 10 that crossed, one batch for them and the slice's two.
func TestASecondPruneReadsOnlyWhatCrossedTheFloorAndASliceOfTheKeptBlocks(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 607)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 607)
	nameBlocks(t, fixture.db, fixture.blockchainID, "position BETWEEN 2 AND 351")
	retention := smallBatches(fixture)
	captured, statements := testutil.CaptureSQL(fixture.db)
	retention.db = captured

	first, err := retention.Prune(context.Background())
	if err != nil || first.Deleted != 0 || first.Referenced != 350 || first.Held != 607 || first.More {
		t.Fatalf("the first prune = %+v, %v; want the 350 named blocks read and kept", first, err)
	}
	seedChain(t, fixture.db, fixture.blockchainID, 608, 617)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 617)
	*statements = nil
	second, err := retention.Prune(context.Background())
	if err != nil || second.Deleted != 10 || second.Referenced != 350 || second.More ||
		second.Held != countBlocks(t, fixture.db, fixture.blockchainID) {
		t.Fatalf("the second prune = %+v, %v; want the 10 blocks past the floor deleted, 350 kept and every block held",
			second, err)
	}
	if batches := batchesIn(*statements); batches != 1+retention.sweep {
		t.Fatalf("the second prune ran %d batches, want 1 for the blocks that crossed the floor and %d of the kept ones",
			batches, retention.sweep)
	}
}

// What a walk from the oldest block leaves, one statement in a transaction rolled back: the blocks, and how many of
// those it read it kept.
func walkEverything(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, oldest, floor int64) ([]string, int64) {
	t.Helper()
	keep, err := NewRetention(db, blockchainID, testStream, 4).keepArms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	walk := db.Begin()
	defer walk.Rollback()
	var read, deleted int64
	if err := walk.Raw(`SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND position > ? AND position < ?`,
		blockchainID, oldest, floor).Scan(&read).Error; err != nil {
		t.Fatal(err)
	}
	if err := walk.Raw(`
		WITH gone AS (
		    DELETE FROM chain_blocks AS block
		     WHERE block.blockchain_id = ? AND block.position > ? AND block.position < ? AND `+
		strings.Join(keep, " AND ")+`
		    RETURNING 1)
		SELECT count(*) FROM gone`, blockchainID, oldest, floor).Scan(&deleted).Error; err != nil {
		t.Fatal(err)
	}
	return blocksOf(t, walk, blockchainID), read - deleted
}

func blocksOf(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) []string {
	t.Helper()
	var blocks []string
	if err := db.Raw(`SELECT position || ' ' || block_hash || ' ' || status FROM chain_blocks WHERE blockchain_id = ?
		ORDER BY position, block_hash`, blockchainID).Scan(&blocks).Error; err != nil {
		t.Fatal(err)
	}
	return blocks
}

// A prune that goes on from where it stopped leaves, once a round of its kept blocks is read, the blocks a walk from
// the oldest block leaves, and counts what that walk kept: after kept blocks lose their rows (one past the first
// slice), a named, an unnamed and an orphaned block land below where it stopped, a history page adds a block below
// the oldest, the floor moves up 20, and a tag binds below where it stopped.
func TestAResumedPruneLeavesTheBlocksAFullWalkLeaves(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	seedChain(t, db, network, 2, 1000)
	advanceCheckpoint(t, db, network, 1000)
	safe := func(position int64) {
		testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET safe_position = ?, safe_hash = ? WHERE blockchain_id = ?`,
			position, testHash(int(position)), network)
	}
	safe(720)
	// Every fourth block to 640 named by a key, one by a key with the network, four by their hash.
	nameBlocks(t, db, network, "position % 4 = 0 AND position <= 640")
	testutil.MustExec(t, db, `CREATE TABLE later_cases (id uuid, blockchain_id uuid,
		FOREIGN KEY (id, blockchain_id) REFERENCES chain_blocks (id, blockchain_id))`)
	testutil.MustExec(t, db, `INSERT INTO later_cases VALUES (?, ?)`, blockID(t, db, network, 650), network)
	testutil.MustExec(t, db, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance)
		VALUES (?, ?, 661, ?, 'node', 0)`, network, fixture.assetID, testHash(661))
	wallet := testutil.SeedDepositWallet(t, db, network, "retention-"+network.String())
	testutil.MustExec(t, db, `
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash,
		                                   chain_balance, ledger_balance, delta)
		VALUES (?, ?, ?, 'deposit_gap', 662, ?, 1, 0, 1)`, network, wallet, fixture.assetID, testHash(662))
	testutil.MustExec(t, db, `
		INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position,
		                                      block_hash, balance, earlier_from_position, earlier_to_position,
		                                      earlier_block_hash, earlier_balance)
		VALUES (?, ?, ?, 0, 665, ?, 1, 0, 663, ?, 1)`, wallet, fixture.assetID, network, testHash(665), testHash(663))
	orphan := func(position int64, hash string) {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (gen_random_uuid(), ?, ?, ?, ?, to_timestamp(?), 'orphaned')`,
			network, position, hash, testHash(int(position)-1), position)
	}
	// A named block's orphaned sibling, which nothing names.
	orphan(8, testHash(1_000_008))

	retention, oldest := smallBatches(fixture), int64(1)
	check := func(step string, floor int64, tagBelowKey bool) {
		t.Helper()
		// The walk reads the blocks as the step left them; the resumed prune must end where it would.
		left, kept := walkEverything(t, db, network, oldest, floor)
		var pruned Pruned
		for runs := 0; runs == 0 || storedCursor(t, db, network).SweptPosition != 0; runs++ {
			if runs == 10 {
				t.Fatalf("%s: no round of the kept blocks ended in 10 runs", step)
			}
			var err error
			if pruned, err = retention.Prune(context.Background()); err != nil || pruned.More || pruned.Floor != floor {
				t.Fatalf("%s: prune = %+v, %v; want one reaching the floor at %d", step, pruned, err, floor)
			}
		}
		if held := blocksOf(t, db, network); !slices.Equal(held, left) {
			t.Fatalf("%s: the resumed prune left %d blocks, a full walk %d:\nresumed %v\nwalk    %v", step, len(held),
				len(left), held, left)
		}
		if tagBelowKey {
			// What it read and kept before the tag bound below it stays counted: those blocks are the window's now.
			var window int64
			cursor := storedCursor(t, db, network)
			if err := db.Raw(`SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND position >= ?
				AND (position, block_hash) <= (?, ?)`, network, floor, cursor.ExaminedPosition, cursor.ExaminedHash).
				Scan(&window).Error; err != nil {
				t.Fatal(err)
			}
			kept += window
		}
		if pruned.Referenced != kept || pruned.Held != int64(len(left)) {
			t.Fatalf("%s: prune = %+v; want %d referenced and %d held", step, pruned, kept, len(left))
		}
	}
	check("the first prune", 720, false)

	testutil.MustExec(t, db, `DELETE FROM later_proofs WHERE block_id IN (SELECT id FROM chain_blocks
		WHERE blockchain_id = ? AND position IN (12, 300, 600))`, network)
	check("three kept blocks lose their rows", 720, false)

	seedChain(t, db, network, 5, 6)
	nameBlocks(t, db, network, "position = 6")
	orphan(719, testHash(0))
	check("a named, an unnamed and an orphaned block land below where it stopped", 720, false)

	seedChain(t, db, network, 0, 0)
	nameBlocks(t, db, network, "position = 0")
	oldest = 0
	check("a history page adds a block below the oldest", 720, false)

	seedChain(t, db, network, 1001, 1020)
	advanceCheckpoint(t, db, network, 1020)
	safe(740)
	check("the floor moves up 20", 740, false)

	seedChain(t, db, network, 501, 501)
	safe(490)
	check("a tag binds below where it stopped", 490, true)
}

// Two replicas' batches take turns on the network's row: one that waited goes on from the key the other committed
// and adds to its count, so no kept block is read or counted twice.
func TestABatchThatWaitedOnTheKeyGoesOnFromTheKeyCommittedMeanwhile(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	seedChain(t, db, network, 2, 600)
	advanceCheckpoint(t, db, network, 600)
	nameBlocks(t, db, network, "position BETWEEN 2 AND 201")
	testutil.MustExec(t, db, `INSERT INTO chain_blocks_retention_cursors (blockchain_id) VALUES (?)`, network)
	other := db.Begin()
	defer other.Rollback()
	if err := other.Exec(`SELECT 1 FROM chain_blocks_retention_cursors WHERE blockchain_id = ? FOR UPDATE`,
		network).Error; err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	var pruned Pruned
	go func() {
		var err error
		pruned, err = smallBatches(fixture).Prune(context.Background())
		done <- err
	}()
	waitForLockWait(t, db)
	// As the other replica's batches leave it: read to block 101, the 100 named blocks there kept.
	if err := other.Exec(`UPDATE chain_blocks_retention_cursors SET examined_position = 101, examined_hash = ?, kept = 100
		WHERE blockchain_id = ?`, testHash(101), network).Error; err != nil {
		t.Fatal(err)
	}
	if err := other.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || pruned.Referenced != 200 || pruned.Deleted != 143 {
		t.Fatalf("prune = %+v, %v; want 200 kept, counted once, and blocks 202..344 deleted", pruned, err)
	}
	if cursor := storedCursor(t, db, network); cursor.ExaminedPosition != 344 || cursor.ExaminedHash != testHash(344) {
		t.Fatalf("the prune stopped at %+v, want the last block below the floor, 344", cursor)
	}
}

// Two replicas prune one network at once: their batches take turns on its row, so together they leave what one walk
// leaves, delete each unnamed block once and count each named one once.
func TestTwoPrunesAtOnceCountEachKeptBlockOnce(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	seedChain(t, db, network, 2, 1000)
	advanceCheckpoint(t, db, network, 1000)
	nameBlocks(t, db, network, "position % 3 = 0")
	left, kept := walkEverything(t, db, network, 1, 745)
	done := make(chan error, 2)
	var deleted atomic.Int64
	for range 2 {
		go func() {
			for range 3 {
				pruned, err := smallBatches(fixture).Prune(context.Background())
				if err != nil {
					done <- err
					return
				}
				deleted.Add(pruned.Deleted)
			}
			done <- nil
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || deleted.Load() != 743-kept || pruned.Deleted != 0 || pruned.Referenced != kept ||
		pruned.Held != countBlocks(t, db, network) || !slices.Equal(blocksOf(t, db, network), left) {
		t.Fatalf("two prunes at once deleted %d, then %+v, %v; want the %d unnamed blocks deleted once and %d kept",
			deleted.Load(), pruned, err, 743-kept, kept)
	}
}

// Starting a network over deletes its row with its blocks: a batch that finds no row reads nothing and fails nothing,
// and the next run makes the row again and reads from the oldest block.
func TestAPruneGoesOnAfterItsRowIsGone(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	seedChain(t, db, network, 2, 600)
	advanceCheckpoint(t, db, network, 600)
	nameBlocks(t, db, network, "position BETWEEN 2 AND 101")
	retention := smallBatches(fixture)
	if pruned, err := retention.Prune(context.Background()); err != nil || pruned.Deleted != 243 || pruned.Referenced != 100 {
		t.Fatalf("the first prune = %+v, %v; want blocks 102..344 deleted and the 100 named kept", pruned, err)
	}
	testutil.MustExec(t, db, `DELETE FROM chain_blocks_retention_cursors WHERE blockchain_id = ?`, network)
	keep, err := retention.keepArms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	args := []any{sql.Named("network", network), sql.Named("oldest", int64(1)), sql.Named("lowest", int64(2)),
		sql.Named("limit", 50), sql.Named("floor", int64(345))}
	for _, sweep := range []bool{false, true} {
		var batch struct{ Scanned, Deleted int64 }
		if err := db.Raw(batchStatement(sweep, keep), args...).Scan(&batch).Error; err != nil || batch.Scanned != 0 {
			t.Fatalf("a batch (sweep %v) with no row = %+v, %v; want nothing read", sweep, batch, err)
		}
	}
	testutil.MustExec(t, db, `DELETE FROM later_proofs WHERE block_id IN (SELECT id FROM chain_blocks
		WHERE blockchain_id = ? AND position <= 51)`, network)
	pruned, err := retention.Prune(context.Background())
	if err != nil || pruned.Deleted != 50 || pruned.Referenced != 50 || pruned.Held != countBlocks(t, db, network) {
		t.Fatalf("the prune after the row went = %+v, %v; want blocks 2..51 deleted and 52..101 kept", pruned, err)
	}
	if cursor := storedCursor(t, db, network); cursor.ExaminedPosition != 101 || cursor.Kept != 50 {
		t.Fatalf("the row made again = %+v, want it at block 101 with 50 kept", cursor)
	}
}

// Polls until another session of the test's database waits on a lock.
func waitForLockWait(t *testing.T, db *gorm.DB) {
	t.Helper()
	for range 1000 {
		var waiting int64
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the prune never waited on the network's row")
}

// A batch seeks to the stored key whatever the statistics say: with a scalar lower bound beside the row comparison,
// the scan read the index from the oldest block to the key each batch, so a walk was quadratic in what it kept. So
// does the count after the key. Each is planned with its values, then as a pooled connection plans it after five runs
// of its prepared statement, when PostgreSQL may keep a plan made without them.
func TestABatchSeeksToItsKey(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	testutil.MustExec(t, db, `ANALYZE`)
	seedChain(t, db, network, 2, 20_256)
	advanceCheckpoint(t, db, network, 20_256)
	// Each pass ten blocks after its key, far from the oldest block.
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks_retention_cursors (blockchain_id, examined_position, examined_hash, swept_position,
		                                            swept_hash)
		VALUES (?, 19990, ?, 19980, ?)`, network, testHash(19_990), testHash(19_980))
	keep, err := NewRetention(db, network, testStream, 4).keepArms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"network": "'" + network.String() + "'::uuid", "oldest": "1", "lowest": "2",
		"limit": "50", "floor": "20001", "position": "19990", "hash": "'" + testHash(19_990) + "'"}
	explain := func(statement, mode string) (planBuffers, []byte) {
		var named, given []string
		for _, name := range []string{"network", "oldest", "lowest", "limit", "floor", "position", "hash"} {
			if strings.Contains(statement, "@"+name) {
				given = append(given, values[name])
				named = append(named, "@"+name, fmt.Sprintf("$%d", len(given)))
			}
		}
		var plan []byte
		rolledBack := db.Begin()
		defer rolledBack.Rollback()
		testutil.MustExec(t, rolledBack, `PREPARE explained AS `+strings.NewReplacer(named...).Replace(statement))
		testutil.MustExec(t, rolledBack, `SET LOCAL plan_cache_mode = `+mode)
		// Five runs, each undone, so the plan cache counts them and the rows stay as they were.
		for range 5 {
			testutil.MustExec(t, rolledBack, `SAVEPOINT run`)
			testutil.MustExec(t, rolledBack, `EXECUTE explained (`+strings.Join(given, ", ")+`)`)
			testutil.MustExec(t, rolledBack, `ROLLBACK TO SAVEPOINT run`)
		}
		err := rolledBack.Raw(`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE explained (` + strings.Join(given, ", ") +
			`)`).Row().Scan(&plan)
		testutil.MustExec(t, rolledBack, `DEALLOCATE explained`)
		var explained []struct{ Plan planBuffers }
		if err != nil || json.Unmarshal(plan, &explained) != nil || len(explained) != 1 {
			t.Fatalf("explain: %v", err)
		}
		return explained[0].Plan, plan
	}
	const absent = `SELECT pg_clear_relation_stats('public', 'chain_blocks'),
		(SELECT count(pg_clear_attribute_stats('public', 'chain_blocks', attname::text, false)) FROM pg_attribute
		  WHERE attrelid = 'public.chain_blocks'::regclass AND attnum > 0 AND NOT attisdropped)`
	for _, statistics := range []struct{ name, sql string }{
		{"statistics from before the blocks", ""}, {"no statistics", absent}, {"fresh statistics", "ANALYZE chain_blocks"},
	} {
		if statistics.sql != "" {
			testutil.MustExec(t, db, statistics.sql)
		}
		for _, mode := range []string{"force_custom_plan", "auto"} {
			for _, sweep := range []bool{false, true} {
				read, plan := explain(batchStatement(sweep, keep), mode)
				// Ten blocks and a few index pages; read from the oldest block to the key, about three hundred.
				candidate := read.find("CTE candidate")
				if candidate == nil || candidate.Hit+candidate.Read > 100 {
					t.Fatalf("%s, %s: a batch (sweep %v) read its candidates as %+v over 20,255 blocks:\n%s",
						statistics.name, mode, sweep, candidate, plan)
				}
				t.Logf("%s, %s: a batch (sweep %v) read %d buffers for its candidates", statistics.name, mode, sweep,
					candidate.Hit+candidate.Read)
			}
			// The 266 blocks after the key and the oldest, never each of the network's 20,256: a seq scan of them is
			// about 600 buffers, an index read that filters them about 20,000.
			read, plan := explain(retentionUnread, mode)
			if read.Hit+read.Read > 400 {
				t.Fatalf("%s, %s: the count read %d buffers over 20,256 blocks:\n%s", statistics.name, mode,
					read.Hit+read.Read, plan)
			}
			t.Logf("%s, %s: the count read %d buffers", statistics.name, mode, read.Hit+read.Read)
		}
	}
}

type planBuffers struct {
	Subplan string        `json:"Subplan Name"`
	Hit     int64         `json:"Shared Hit Blocks"`
	Read    int64         `json:"Shared Read Blocks"`
	Plans   []planBuffers `json:"Plans"`
}

func (node *planBuffers) find(subplan string) *planBuffers {
	if node.Subplan == subplan {
		return node
	}
	for i := range node.Plans {
		if found := node.Plans[i].find(subplan); found != nil {
			return found
		}
	}
	return nil
}

// A row that names a candidate after its batch read the keys fails the delete on the key, as a NO ACTION key refuses
// (23503) or a RESTRICT one (23001): the batch runs again once, when its read sees the row; a second refusal is an
// error, and the batch moved nothing. The refusal stands in for that race, on a sequence, which no rollback undoes.
func TestAPruneThatMeetsANewKeyRunsItsBatchAgainOnce(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		refusal  string
		refusals int
	}{{"foreign_key_violation", 1}, {"restrict_violation", 1}, {"foreign_key_violation", 2}, {"restrict_violation", 2}} {
		refusals := test.refusals
		t.Run(fmt.Sprint(test.refusal, refusals), func(t *testing.T) {
			t.Parallel()
			fixture := newScannerFixture(t, 4, nil)
			seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
			advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
			testutil.MustExec(t, fixture.db, `CREATE SEQUENCE racing_key`)
			testutil.MustExec(t, fixture.db, fmt.Sprintf(`
				CREATE FUNCTION refuse_as_a_key() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
				    IF OLD.position = 2 AND nextval('racing_key') <= %d THEN
				        RAISE %s USING MESSAGE = 'a row named this block after the read';
				    END IF;
				    RETURN OLD;
				END $$`, refusals, test.refusal))
			testutil.MustExec(t, fixture.db, `CREATE TRIGGER refuse_as_a_key BEFORE DELETE ON chain_blocks
				FOR EACH ROW EXECUTE FUNCTION refuse_as_a_key()`)

			pruned, err := smallBatches(fixture).Prune(context.Background())
			if refusals == 1 && (err != nil || pruned.Deleted != 343) {
				t.Fatalf("prune past one refusal = %+v, %v; want the batch run again", pruned, err)
			}
			if refusals == 2 && err == nil {
				t.Fatalf("prune past two refusals = %+v, want an error", pruned)
			}
			if cursor := storedCursor(t, fixture.db, fixture.blockchainID); refusals == 2 &&
				(cursor != retentionCursor{} || len(heldPositions(t, fixture.db, fixture.blockchainID)) != 600) {
				t.Fatalf("the refused batch left the network's prune at %+v; want nothing read and every block held", cursor)
			}
		})
	}
}

// A history page holds the blocks it read (KEY SHARE) until it links them: a prune passes them by, never waits, and
// the next reads the one it passed by again.
func TestAPrunePassesByABlockAnotherTransactionHolds(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	page := fixture.db.Begin()
	defer page.Rollback()
	if err := page.Exec(`SELECT 1 FROM chain_blocks WHERE blockchain_id = ? AND position = 100 FOR KEY SHARE`,
		fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	var pruned Pruned
	go func() {
		var err error
		pruned, err = smallBatches(fixture).Prune(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || pruned.Deleted != 342 {
			t.Fatalf("prune = %+v, %v; want every block but the held one deleted", pruned, err)
		}
	case <-time.After(30 * time.Second):
		page.Rollback()
		<-done
		t.Fatal("the prune waited on a block a page held")
	}
	if held := heldPositions(t, fixture.db, fixture.blockchainID); held[1] != 100 {
		t.Fatalf("held %v...: the block the page held went", held[:3])
	}
	page.Rollback()
	if pruned, err := smallBatches(fixture).Prune(context.Background()); err != nil || pruned.Deleted != 1 ||
		heldPositions(t, fixture.db, fixture.blockchainID)[1] == 100 {
		t.Fatalf("the prune after the page let go = %+v, %v; want block 100 deleted", pruned, err)
	}
}

// A recovery hold's readers read blocks by time and height around its opening: nothing is pruned while it is open.
func TestAPruneWaitsOutAnOpenRecoveryHold(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	accept := testutil.OpenRecoveryHold(t, fixture.db)

	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || !pruned.Paused || pruned.Deleted != 0 || len(heldPositions(t, fixture.db, fixture.blockchainID)) != 600 {
		t.Fatalf("prune under a recovery hold = %+v, %v; want nothing deleted", pruned, err)
	}
	accept()
	if pruned, err = smallBatches(fixture).Prune(context.Background()); err != nil || pruned.Paused || pruned.Deleted != 343 {
		t.Fatalf("prune once the hold is accepted = %+v, %v", pruned, err)
	}
}

// A run that reaches the end of its time stops between batches and says so; the next run goes on from where it stopped.
func TestAPruneOutOfTimeStopsBetweenBatches(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	ctx, cancel := context.WithTimeout(context.Background(), retentionMargin/2)
	defer cancel()
	pruned, err := smallBatches(fixture).Prune(ctx)
	if err != nil || !pruned.More || pruned.Deleted != 0 {
		t.Fatalf("a prune with less than its margin left = %+v, %v; want it to stop before a batch", pruned, err)
	}
	if pruned, err = smallBatches(fixture).Prune(context.Background()); err != nil || pruned.More || pruned.Deleted != 343 {
		t.Fatalf("the next prune = %+v, %v", pruned, err)
	}
}

// The task is optional, runs every ten minutes, and runs again at once after a run its time cut short.
func TestTheRetentionTaskRunsAgainAtOnceAfterARunCutShort(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	task := smallBatches(fixture).Task("canonical-test-retention")
	if !task.Optional || task.CycleDelay == nil || *task.CycleDelay != retentionInterval || task.Timeout <= retentionMargin {
		t.Fatalf("task = %+v, want an optional ten-minute lane with time for a batch past its margin", task)
	}
	short, cancel := context.WithTimeout(context.Background(), retentionMargin/2)
	defer cancel()
	if err := task.Do(short); err != nil || !task.Again() {
		t.Fatalf("a run cut short = %v, again %v; want it to run again at once", err, task.Again())
	}
	if err := task.Do(context.Background()); err != nil || task.Again() {
		t.Fatalf("a run that reached the floor = %v, again %v", err, task.Again())
	}
	if held := heldPositions(t, fixture.db, fixture.blockchainID); len(held) != 257 {
		t.Fatalf("held %d blocks after the task's runs, want 257", len(held))
	}
}

// The deepest rewind the scanner follows, right after a prune: its ancestor is still held, and the rewind runs.
func TestARewindAtTheDeepestDepthRightAfterAPruneIsHandled(t *testing.T) {
	t.Parallel()
	const depth = 200
	for _, test := range []struct {
		name   string
		forkAt int64
		halts  string
	}{{"at the deepest depth", 1000 - depth, ""}, {"one deeper", 1000 - depth - 1, "reorg_depth_exceeded"}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newScannerFixture(t, depth, nil)
			seedChain(t, fixture.db, fixture.blockchainID, 2, 1000)
			advanceCheckpoint(t, fixture.db, fixture.blockchainID, 1000)
			if _, err := smallBatches(fixture).Prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			// The node agrees through forkAt and carries another branch above it, one block longer.
			fork := func(position int64) string { return testHash(int(position) + 1_000_000) }
			for position := int64(1000 - depth - 1); position <= test.forkAt; position++ {
				fixture.source.setBlock(emptyBlock(uint64(position), testHash(int(position)), testHash(int(position)-1)))
			}
			parent := testHash(int(test.forkAt))
			for position := test.forkAt + 1; position <= 1001; position++ {
				fixture.source.setBlock(emptyBlock(uint64(position), fork(position), parent))
				parent = fork(position)
			}
			fixture.source.setHeads(1001, fork(1001))

			result, err := fixture.scanner.RunOnce(context.Background())
			checkpoint := fixture.checkpoint(t)
			if test.halts != "" {
				if !errors.Is(err, ErrHalted) || checkpoint.HaltReason == nil || *checkpoint.HaltReason != test.halts {
					t.Fatalf("RunOnce = %v, halted %v; want %s", err, checkpoint.HaltReason, test.halts)
				}
				return
			}
			if err != nil || result.Outcome != OutcomeRewound || result.ReorgDepth != depth ||
				result.NextPosition != test.forkAt+1 || checkpoint.HaltedAt != nil {
				t.Fatalf("RunOnce = %+v, %v; want a %d-block rewind to %d", result, err, depth, test.forkAt)
			}
		})
	}
}

// A node far behind at a position the prune deleted holds the oldest block's chain as far as the scanner can tell:
// it waits. Below the oldest block it holds no chain the network read, as a testnet that restarted.
func TestANodeBehindAtAPrunedPositionWaitsAndOneBelowEveryBlockHalts(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	if _, err := smallBatches(fixture).Prune(context.Background()); err != nil {
		t.Fatal(err)
	}

	fixture.source.setHeads(100, testHash(100))
	_, err := fixture.scanner.RunOnce(context.Background())
	checkpoint := fixture.checkpoint(t)
	if err == nil || errors.Is(err, ErrHalted) || checkpoint.HaltedAt != nil || checkpoint.LastError == nil ||
		*checkpoint.LastError != "node_head_behind_checkpoint" {
		t.Fatalf("RunOnce = %v, halted %v; want a wait as node_head_behind_checkpoint", err, checkpoint.HaltReason)
	}

	fixture.source.setHeads(0, testHash(0xdead))
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("RunOnce under every block = %v, want the network halted", err)
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.HaltReason == nil || *checkpoint.HaltReason != NodeHeadBelowCheckpoint {
		t.Fatalf("halt reason = %v, want %s", checkpoint.HaltReason, NodeHeadBelowCheckpoint)
	}
}

// The re-anchor door moves the checkpoint to a finalized block above a gap; a prune before and after it keeps the
// scanner going from the new anchor.
func TestAReanchorAfterAPruneScansOnAndPrunesAgain(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
	if _, err := smallBatches(fixture).Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		anchor, err := EnsureAnchorBlock(tx, fixture.blockchainID, testStream, BlockHeader{
			Position: 2000, Hash: testHash(2000), ParentHash: testHash(1999), BlockTime: time.Unix(2000, 0).UTC()})
		if err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_sync_checkpoints SET next_position = 2001, last_block_id = ?, last_block_hash = ?,
			version = version + 1 WHERE blockchain_id = ?`, anchor.ID, testHash(2000), fixture.blockchainID).Error
	}); err != nil {
		t.Fatalf("re-anchor: %v", err)
	}
	fixture.source.setBlock(emptyBlock(2001, testHash(2001), testHash(2000)))
	fixture.source.setHeads(2001, testHash(2001))
	if result, err := fixture.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeBlock {
		t.Fatalf("the first block past the anchor = %+v, %v", result, err)
	}
	pruned, err := smallBatches(fixture).Prune(context.Background())
	// The window's 256 blocks: 2001, the anchor and 254 of the old segment, 347..600.
	if err != nil || pruned.Floor != 347 || pruned.Deleted != 2 || pruned.Held != 257 {
		t.Fatalf("the prune after the re-anchor = %+v, %v", pruned, err)
	}
}

// Each key's check (and the database's own on delete) reads by index: a seq scan of bitcoin_utxos per deleted block
// is minutes a batch on a large install. The checkpoint holds one row a stream.
func TestEveryKeyToABlockReadsByIndex(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var unindexed []string
	if err := db.Raw(`
		SELECT reference.conrelid::regclass::text || ' (' || reference.conname || ')'
		  FROM pg_constraint AS reference
		 WHERE reference.contype = 'f' AND reference.confrelid = 'public.chain_blocks'::regclass
		   AND reference.conrelid <> 'public.chain_sync_checkpoints'::regclass
		   AND NOT EXISTS (SELECT 1 FROM pg_index AS index
		                    WHERE index.indrelid = reference.conrelid AND index.indkey[0] = reference.conkey[1])
		 ORDER BY 1`).Scan(&unindexed).Error; err != nil {
		t.Fatal(err)
	}
	if len(unindexed) > 0 {
		t.Fatalf("keys to chain_blocks with no index on their first column: %s", strings.Join(unindexed, ", "))
	}
}

// A NO ACTION key looks for another block with the deleted one's key before it reads its own rows. On statistics taken
// while the network held a few blocks, the look by id and network read the network's whole index for each deleted
// block: 10.8 ms a block at 100,000 blocks, 72 s for a batch of 5,000 at 1.1 million. A RESTRICT key skips the look.
func TestEveryKeyToABlockByIdAndNetworkRefusesWithoutLookingForAnother(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var keys []struct {
		Name     string `gorm:"column:name"`
		Restrict bool   `gorm:"column:is_restrict"`
	}
	if err := db.Raw(`
		SELECT reference.conrelid::regclass::text || ' (' || reference.conname || ')' AS name,
		       reference.confdeltype = 'r' AS is_restrict
		  FROM pg_constraint AS reference
		 WHERE reference.contype = 'f' AND reference.confrelid = 'public.chain_blocks'::regclass
		   AND cardinality(reference.confkey) > 1
		 ORDER BY 1`).Scan(&keys).Error; err != nil {
		t.Fatal(err)
	}
	if len(keys) < 6 {
		t.Fatalf("read %d keys to a block by id and network; the check would be vacuous", len(keys))
	}
	for _, key := range keys {
		if !key.Restrict {
			t.Errorf("%s looks for another block before it refuses a delete: declare it ON DELETE RESTRICT", key.Name)
		}
	}
}

// A block hash stored outside chain_blocks names a block: its table holds a key to it, Retention keeps it by hash
// (namedByHash), or nothing reads it against chain_blocks. A new one fails here until it is placed.
func TestEveryStoredBlockHashIsKeptOrReadAlone(t *testing.T) {
	t.Parallel()
	readAlone := map[string]string{
		"chain_event_observations.block_hash": "where a provider saw an event; nothing compares it to a block",
		"treasury_counts.block_hash":          "a Count's evidence; nothing compares it to a block",
	}
	kept := map[string]bool{}
	for _, named := range namedByHash {
		kept[named.table+"."+named.hash] = true
	}
	db := testutil.NewPostgresDB(t)
	var columns []struct {
		Column string `gorm:"column:name"`
		Keyed  bool   `gorm:"column:keyed"`
	}
	stored := map[string]bool{}
	if err := db.Raw(`
		SELECT class.relname || '.' || attribute.attname AS name,
		       EXISTS (SELECT 1 FROM pg_constraint AS reference
		                WHERE reference.contype = 'f' AND reference.conrelid = class.oid
		                  AND reference.confrelid = 'public.chain_blocks'::regclass) AS keyed
		  FROM pg_attribute AS attribute
		  JOIN pg_class AS class ON class.oid = attribute.attrelid AND class.relkind = 'r'
		  JOIN pg_namespace AS namespace ON namespace.oid = class.relnamespace AND namespace.nspname = 'public'
		 WHERE attribute.attname LIKE '%block_hash' AND attribute.attnum > 0 AND NOT attribute.attisdropped
		   AND class.relname <> 'chain_blocks'
		 ORDER BY 1`).Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	if len(columns) < 8 {
		t.Fatalf("read %d block hash columns; the check would be vacuous", len(columns))
	}
	for _, column := range columns {
		stored[column.Column] = true
		if !column.Keyed && !kept[column.Column] && readAlone[column.Column] == "" {
			t.Errorf("%s names a block with no key to it: keep it in namedByHash, or say here why nothing reads it "+
				"against chain_blocks", column.Column)
		}
	}
	for column := range kept {
		if !stored[column] {
			t.Errorf("namedByHash names %s, which the schema no longer has", column)
		}
	}
}

// The scale an install meets on its first run: 100,000 blocks behind the window, deleted in batches with their pauses.
func TestAPruneOfAHundredThousandBlocks(t *testing.T) {
	testutil.Budget(t)
	fixture := newScannerFixture(t, 4, nil)
	seedChain(t, fixture.db, fixture.blockchainID, 2, 100_256)
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, 100_256)
	started := time.Now()
	var pruned Pruned
	var err error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		pruned, err = NewRetention(runtime, fixture.blockchainID, testStream, 4).Prune(context.Background())
	})
	elapsed := time.Since(started)
	if err != nil || pruned.Deleted != 99_999 || pruned.Held != 257 || pruned.More {
		t.Fatalf("prune = %+v, %v", pruned, err)
	}
	t.Logf("pruned %d blocks in %s", pruned.Deleted, elapsed)
	if elapsed > time.Minute {
		t.Fatalf("pruning 100,000 blocks took %s, past its minute", elapsed)
	}
}

// Adds up the time of the batches that read a slice of the kept blocks again.
type sliceTime struct {
	logger.Interface
	took *time.Duration
}

func (s sliceTime) LogMode(level logger.LogLevel) logger.Interface {
	return sliceTime{Interface: s.Interface.LogMode(level), took: s.took}
}

func (s sliceTime) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if statement, _ := fc(); strings.Contains(statement, "swept_position = CASE") {
		*s.took += time.Since(begin)
	}
	s.Interface.Trace(ctx, begin, fc, err)
}

// Every table and index of the schema as if never analyzed.
const clearRetentionStatistics = `
	DO $$
	DECLARE
	    relation record;
	BEGIN
	    FOR relation IN
	        SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'i')
	    LOOP
	        PERFORM pg_clear_relation_stats('public', relation.relname);
	    END LOOP;
	    FOR relation IN
	        SELECT c.relname, a.attname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	          JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	         WHERE n.nspname = 'public' AND c.relkind = 'r'
	    LOOP
	        PERFORM pg_clear_attribute_stats('public', relation.relname, relation.attname, false);
	    END LOOP;
	END $$`

// A run beside a million kept blocks, each named by one of a million balance readings, reads the blocks that crossed
// its floor and its slice of the kept ones, never all of them: on each statistics state the 5,000 blocks that crossed
// go in two batches and the slice in twenty, as the runtime role, inside 20 s (a walk of the kept blocks pauses 20 s
// alone). The walk before them reads every block once, from the oldest.
func TestAPruneBesideAMillionKeptBlocks(t *testing.T) {
	testutil.Budget(t)
	// 1.1 million blocks and a million addresses: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	fixture := newScannerFixture(t, 4, nil)
	db, network := fixture.db, fixture.blockchainID
	// Statistics from before the blocks: the fixture analyzed, nothing since.
	testutil.MustExec(t, db, `ANALYZE`)
	for _, table := range []string{"chain_blocks", "wallets", "deposit_wallets", "deposit_balance_readings"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	blocks := func(from, to int64) {
		for ; from <= to; from += 250_000 {
			testutil.MustExec(t, db, `
				INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
				SELECT gen_random_uuid(), ?, position, '0x' || lpad(to_hex(position), 64, '0'),
				       '0x' || lpad(to_hex(position - 1), 64, '0'), to_timestamp(position), 'canonical'
				  FROM generate_series(?::bigint, ?::bigint) AS position`, network, from, min(from+249_999, to))
		}
	}
	const kept, above = 1_000_000, 100_256
	head := int64(1 + kept + above)
	blocks(2, head)
	advanceCheckpoint(t, db, network, head)
	first := testutil.SeedDepositWallet(t, db, network, "retention-scale-first")
	// Nothing moved at these addresses, so their kept totals stay empty: their triggers, a recount of each row's
	// effects, are off while they are made.
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, statement := range []string{`ALTER TABLE wallets DISABLE TRIGGER USER`,
			`ALTER TABLE deposit_wallets DISABLE TRIGGER USER`} {
			if err := tx.Exec(statement).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`
			WITH made AS (
			    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			    SELECT gen_random_uuid(), 'retention-scale-' || n, wallet.meta_id, 1000 + n, 'm/test/' || (1000 + n)
			      FROM generate_series(1, ?) AS n, wallets AS wallet WHERE wallet.id = ?
			    RETURNING id, address)
			INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
			                             history_sync_status, requested_by)
			SELECT made.id, ?, made.id, made.address, 'seeded', made.address, 'active', 'pending', 'retention-scale'
			  FROM made`, kept, first, network).Error; err != nil {
			return err
		}
		if err := tx.Exec(`ALTER TABLE deposit_wallets ENABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		return tx.Exec(`ALTER TABLE wallets ENABLE TRIGGER USER`).Error
	}); err != nil {
		t.Fatalf("seed a million addresses: %v", err)
	}
	// Each address's reading names one kept block, 2 to 1,000,001.
	testutil.MustExec(t, db, `
		INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position,
		                                      block_hash, balance)
		SELECT deposit.id, ?, deposit.blockchain_id, 0, numbered.position, '0x' || lpad(to_hex(numbered.position), 64, '0'), 1
		  FROM (SELECT id, 1 + row_number() OVER (ORDER BY id) AS position FROM deposit_wallets
		         WHERE blockchain_id = ? AND id <> ?) AS numbered
		  JOIN deposit_wallets AS deposit ON deposit.id = numbered.id`, fixture.assetID, network, first)

	prune := func() (Pruned, int, time.Duration, time.Duration) {
		var pruned Pruned
		var statements *[]string
		var slice time.Duration
		var err error
		started := time.Now()
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			var captured *gorm.DB
			captured, statements = testutil.CaptureSQL(runtime)
			captured = captured.Session(&gorm.Session{Logger: sliceTime{Interface: captured.Logger, took: &slice}})
			ctx, cancel := context.WithTimeout(context.Background(), retentionTimeout)
			defer cancel()
			pruned, err = NewRetention(captured, network, testStream, 4).Prune(ctx)
		})
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		return pruned, batchesIn(*statements), time.Since(started), slice
	}
	walk, batches, took, slice := prune()
	t.Logf("the first walk: %+v in %d batches, %s, the slice of kept blocks %s", walk, batches, took, slice)
	if walk.Deleted != above-256 || walk.Referenced != kept || walk.More {
		t.Fatalf("the first walk = %+v; want the %d unnamed blocks below the floor deleted and the %d named kept",
			walk, above-256, kept)
	}
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the blocks", "", ""},
		{"no statistics but the blocks'", clearRetentionStatistics, "chain_blocks"},
		{"no statistics but the readings'", clearRetentionStatistics, "deposit_balance_readings"},
		{"no statistics", clearRetentionStatistics, ""}, {"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		blocks(head+1, head+5000)
		head += 5000
		advanceCheckpoint(t, db, network, head)
		if state.sql != "" {
			testutil.MustExec(t, db, state.sql)
		}
		if state.analyze != "" {
			testutil.MustExec(t, db, `ANALYZE `+state.analyze)
		}
		pruned, batches, took, slice := prune()
		t.Logf("%s: %+v in %d batches, %s, the slice of kept blocks %s", state.label, pruned, batches, took, slice)
		if pruned.Deleted != 5000 || pruned.More || batches > 2+retentionSweep || took > 20*time.Second {
			t.Errorf("%s: a run after 5,000 blocks crossed the floor = %+v in %d batches and %s; want them deleted in "+
				"at most %d batches inside 20 s", state.label, pruned, batches, took, 2+retentionSweep)
		}
	}
}
