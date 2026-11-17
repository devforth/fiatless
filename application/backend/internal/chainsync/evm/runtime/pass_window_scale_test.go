package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// D1 (nile2, 2026-11-17): bounded by the joined checkpoint, every live run's read of the untraceable passes scanned
// all of chain_blocks (81,559 buffers at 2.2 million blocks, 407,000 at 11 million). Beside two million blocks of
// the network and a tenth as many of another, on statistics from before them, on none and on fresh ones, under custom
// and generic plans, it reads a few pages, and the passed block commits. FIATLESS_PASS_WINDOW_BLOCKS sets the count.
func TestTheUntraceablePassReadTouchesItsWindowAloneBesideMillionsOfBlocks(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 2.2 million blocks")
	}
	blocks := 2_000_000
	if value := os.Getenv("FIATLESS_PASS_WINDOW_BLOCKS"); value != "" {
		var err error
		if blocks, err = strconv.Atoi(value); err != nil || blocks < 1 {
			t.Fatalf("FIATLESS_PASS_WINDOW_BLOCKS=%q is not a count", value)
		}
	}
	// Millions of rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	bundle, node, blockchainID, db, block, holder := untraceableRuntime(t, func(context.Context) error {
		return errors.New("execution timeout")
	}, 0)
	live := liveTaskOf(t, bundle, blockchainID)
	if err := runLiveTask(live); err == nil {
		t.Fatal("the untraceable block committed before its pass")
	}
	pass, err := json.Marshal(chainevm.UntraceablePass{
		BlockHash: block.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []chainevm.PassedTransaction{{Hash: block.Transactions()[0].Hash().Hex(),
			Transfers: []chainevm.InternalTransfer{{
				TracePath: "0", From: "0x6000000000000000000000000000000000000006", To: holder, ValueAtomic: "42",
			}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, db, `
		UPDATE chain_blocks SET metadata = metadata || jsonb_build_object(?::text, ?::jsonb)
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?)`,
		chainevm.UntraceablePassKey, string(pass), blockchainID, chainevm.Stream)

	other := uuid.New()
	seedRuntimeNetwork(t, db, other, 56, models.ConfirmationPolicyModeCount)
	// From 1,000 up, above anything the test commits (the scanner stops at its node's head, 41).
	seed := func(network uuid.UUID, from, count int) {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality,
			    metadata)
			SELECT gen_random_uuid(), ?, p, '0x' || md5(?::text || p) || md5(p::text), '0x' || md5(?::text || (p - 1)) ||
			       md5((p - 1)::text), now(), 'canonical', 'finalized', jsonb_build_object('stream', ?::text)
			  FROM generate_series(?::int, ?::int) AS p`,
			network, network.String(), network.String(), chainevm.Stream, from, from+count-1)
	}
	// Statistics as autovacuum's first analyze leaves them, a thousand blocks in, then kept: it is off from here.
	seed(blockchainID, 1000, 1000)
	for _, table := range []string{"chain_blocks", "chain_sync_checkpoints"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
		testutil.MustExec(t, db, `ANALYZE `+table)
	}
	seeded := time.Now()
	seed(blockchainID, 2000, blocks-1000)
	seed(other, 1000, blocks/10)
	t.Logf("seeded %d blocks in %s", blocks+blocks/10, time.Since(seeded).Round(time.Millisecond))

	query, args := evmruntime.UntraceablePassesQuery(blockchainID)
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the blocks", ""},
		{"no statistics", `
			SELECT pg_clear_relation_stats('public', c.relname) FROM pg_class AS c
			 WHERE c.relname IN ('chain_blocks', 'chain_sync_checkpoints') OR c.oid IN (SELECT indexrelid FROM pg_index
			       WHERE indrelid IN ('chain_blocks'::regclass, 'chain_sync_checkpoints'::regclass));
			SELECT pg_clear_attribute_stats('public', c.relname, a.attname, false)
			  FROM pg_class AS c JOIN pg_attribute AS a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			 WHERE c.relname IN ('chain_blocks', 'chain_sync_checkpoints')`},
		{"fresh statistics", `ANALYZE chain_blocks; ANALYZE chain_sync_checkpoints`},
	} {
		for _, statement := range strings.Split(state.sql, ";") {
			if strings.TrimSpace(statement) != "" {
				testutil.MustExec(t, db, statement)
			}
		}
		// Also on a server tuned for parallel scans, which prices a sequential scan lower.
		for _, workers := range []int{2, 8} {
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				if read, plan := windowReadBuffers(t, db, mode, workers, query, args); read > 64 {
					t.Errorf("with %s under %s and %d parallel workers, the pass read touched %d buffers beside %d "+
						"blocks; want its window's few:\n%s", state.label, mode, workers, read, blocks+blocks/10, plan)
				}
			}
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	traced := node.traced.Load()
	started := time.Now()
	if err := runLiveTask(live); err != nil {
		t.Fatalf("the passed block beside %d blocks: %v", blocks+blocks/10, err)
	}
	t.Logf("the live run that read the pass and committed the block took %s", time.Since(started).Round(time.Millisecond))
	if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition <= 34 ||
		checkpoint.LastError != nil || node.traced.Load() != traced {
		t.Fatalf("checkpoint next %d, last error %v, traces %d (were %d); want the passed block committed untraced",
			checkpoint.NextPosition, checkpoint.LastError, node.traced.Load(), traced)
	}
}

// The shared buffers the statement touched, prepared under plan_cache_mode mode, with its plan.
func windowReadBuffers(t *testing.T, db *gorm.DB, mode string, workers int, query string, args []any) (int, string) {
	t.Helper()
	numbered, literals := query, make([]string, 0, len(args))
	for index, arg := range args {
		numbered = strings.Replace(numbered, "?", fmt.Sprintf("$%d", index+1), 1)
		switch value := arg.(type) {
		case int:
			literals = append(literals, strconv.Itoa(value))
		case string, uuid.UUID:
			literals = append(literals, fmt.Sprintf("'%s'", value))
		default:
			t.Fatalf("argument %d is a %T", index, arg)
		}
	}
	// A session keeps a prepared statement past its transaction, so each gets its own name.
	name := "pass_window_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var plan string
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL plan_cache_mode = ` + mode).Error; err != nil {
			return err
		}
		if err := tx.Exec(fmt.Sprintf(`SET LOCAL max_parallel_workers_per_gather = %d`, workers)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`PREPARE ` + name + ` AS ` + numbered).Error; err != nil {
			return err
		}
		if err := tx.Raw(`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE ` + name + `(` +
			strings.Join(literals, ", ") + `)`).Row().Scan(&plan); err != nil {
			return err
		}
		return tx.Exec(`DEALLOCATE ` + name).Error
	}); err != nil {
		t.Fatalf("explain the pass read under %s: %v", mode, err)
	}
	var explained []struct {
		Plan struct {
			Hit  int `json:"Shared Hit Blocks"`
			Read int `json:"Shared Read Blocks"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
		t.Fatalf("read the plan %q: %v", plan, err)
	}
	return explained[0].Plan.Hit + explained[0].Plan.Read, plan
}
