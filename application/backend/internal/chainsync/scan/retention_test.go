package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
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
	retention.batch, retention.pause = 50, 0
	return retention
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

// The safe and finalized tags read their own blocks (C-09's boundTags, the EVM treasury's finalized read), and a stalled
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

// A row that names a candidate after its batch read the keys fails the delete on the key: the batch runs again once,
// when its read sees the row; a second refusal is an error. The refusal stands in for that race, on a sequence, which
// no rollback undoes.
func TestAPruneThatMeetsANewKeyRunsItsBatchAgainOnce(t *testing.T) {
	t.Parallel()
	for _, refusals := range []int{1, 2} {
		t.Run(fmt.Sprint(refusals), func(t *testing.T) {
			t.Parallel()
			fixture := newScannerFixture(t, 4, nil)
			seedChain(t, fixture.db, fixture.blockchainID, 2, 600)
			advanceCheckpoint(t, fixture.db, fixture.blockchainID, 600)
			testutil.MustExec(t, fixture.db, `CREATE SEQUENCE racing_key`)
			testutil.MustExec(t, fixture.db, fmt.Sprintf(`
				CREATE FUNCTION refuse_as_a_key() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
				    IF OLD.position = 2 AND nextval('racing_key') <= %d THEN
				        RAISE foreign_key_violation USING MESSAGE = 'a row named this block after the read';
				    END IF;
				    RETURN OLD;
				END $$`, refusals))
			testutil.MustExec(t, fixture.db, `CREATE TRIGGER refuse_as_a_key BEFORE DELETE ON chain_blocks
				FOR EACH ROW EXECUTE FUNCTION refuse_as_a_key()`)

			pruned, err := smallBatches(fixture).Prune(context.Background())
			if refusals == 1 && (err != nil || pruned.Deleted != 343) {
				t.Fatalf("prune past one refusal = %+v, %v; want the batch run again", pruned, err)
			}
			if refusals == 2 && err == nil {
				t.Fatalf("prune past two refusals = %+v, want an error", pruned)
			}
		})
	}
}

// A history page holds the blocks it read (KEY SHARE) until it links them: a prune passes them by, never waits.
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

// A run that reaches the end of its time stops between batches and says so; the next run goes on from the oldest.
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
