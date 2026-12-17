package ops

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Solana's height rule reads the newest 183 blocks of a network whose scanner holds a million, whatever the planner's
// statistics: none, from before the blocks, or fresh. A plan that walked the network's blocks would grow by 216,000 a day.
func TestTheSolanaHeightRuleReadsOnlyTheNewestBlocksOnAnyStatistics(t *testing.T) {
	testutil.Budget(t)
	if testing.Short() || raceDetector {
		t.Skip("writes a million blocks")
	}
	// A million rows: a server of its own on disk.
	testutil.StartOwnDiskPostgres(t)
	const blocks, budget = 1_000_000, 2 * time.Second
	db := testutilDB(t)
	ctx := context.Background()
	coin, family, network := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'sol-scale', 'Sol', 'SOL')`,
		coin)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, 'solana-scale', 'Solana', 'SOL', ?, true)`, family, coin)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'solana scale', 'SOL', 'devnet')`, network, family)
	if err := provisioning.Seed(ctx, db, []provisioning.Network{{
		BlockchainID: network, Namespace: "solana", Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", NativeDecimals: 9,
		RequiredConfirmations: 1, ProvisioningReason: "recovery scale test", VerificationSource: "test",
	}}, "recovery-test"); err != nil {
		t.Fatal(err)
	}
	payout := seedQueuedPayout(t, db, network, provisioning.DeriveCanonicalAssetID(network, "native"), 2*time.Hour)
	begun, err := BeginRecovery(ctx, db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	testutil.RecoveryPastItsMargin(t, db)
	if err := db.Raw(`SELECT opened_at FROM recovery_holds WHERE id = ?`, begun.Hold.ID).Row().
		Scan(&begun.Hold.OpenedAt); err != nil {
		t.Fatal(err)
	}
	// Statistics from before the blocks: the fixture analyzed, nothing since.
	testutil.MustExec(t, db, `ANALYZE`)
	testutil.MustExec(t, db, `ALTER TABLE chain_blocks SET (autovacuum_enabled = false)`)
	// Every twentieth slot skipped, so no row; the newest 190 blocks made after the recovery's first 5 minutes.
	for from := 1; from <= blocks; from += 250_000 {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			SELECT gen_random_uuid(), ?, slot, '0x' || lpad(to_hex(slot), 64, '0'),
			       '0x' || lpad(to_hex(slot - 1), 64, '0'),
			       CASE WHEN slot > ? - 200 THEN ?::timestamptz + interval '5 minutes 1 second'
			            ELSE ?::timestamptz - make_interval(secs => (? - slot) * 0.4) END,
			       'canonical' FROM generate_series(?::bigint, ?::bigint) AS slot WHERE slot % 20 <> 0`,
			network, blocks, begun.Hold.OpenedAt, begun.Hold.OpenedAt, blocks, from, min(blocks, from+250_000-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag)
		SELECT gen_random_uuid(), blockchain_id, 'live:solana:canonical:v1', position + 1, id, block_hash, 1, 1, position,
		       block_hash, now(), now(), false, 0
		  FROM chain_blocks WHERE blockchain_id = ? AND status = 'canonical' ORDER BY position DESC LIMIT 1`, network)
	const absent = `SELECT pg_clear_relation_stats('public', 'chain_blocks'),
		(SELECT count(pg_clear_attribute_stats('public', 'chain_blocks', attname::text, false)) FROM pg_attribute
		  WHERE attrelid = 'public.chain_blocks'::regclass AND attnum > 0 AND NOT attisdropped)`
	// The last state takes the planner's index scans away: what bounds the read then is the slot window alone.
	for _, statistics := range []struct{ name, sql, plan string }{
		{"statistics from before the blocks", "", ""}, {"no statistics", absent, ""},
		{"fresh statistics", `ANALYZE chain_blocks`, ""},
		{"no statistics and no index scan", absent, `SET LOCAL enable_indexscan = off`},
	} {
		if statistics.sql != "" {
			testutil.MustExec(t, db, statistics.sql)
		}
		var plan []byte
		if err := db.Transaction(func(tx *gorm.DB) error {
			if statistics.plan != "" {
				testutil.MustExec(t, tx, statistics.plan)
			}
			return tx.Raw(`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) SELECT * FROM (`+recoveryNetworksSQL+`) AS network
				WHERE network.blockchain_id = ?`, begun.Hold.ID, network).Row().Scan(&plan)
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan struct {
				Shared int64 `json:"Shared Hit Blocks"`
				Read   int64 `json:"Shared Read Blocks"`
			} `json:"Plan"`
			Took float64 `json:"Execution Time"`
		}
		if err := json.Unmarshal(plan, &explained); err != nil || len(explained) != 1 {
			t.Fatalf("read the plan: %v", err)
		}
		buffers := explained[0].Plan.Shared + explained[0].Plan.Read
		t.Logf("%s: the networks' row read %d buffers in %.1f ms", statistics.name, buffers, explained[0].Took)
		// The rest of the statement reads a few hundred; a walk of the blocks reads tens of thousands.
		if buffers > 5_000 {
			t.Errorf("%s: the networks' row read %d buffers over %d blocks", statistics.name, buffers, blocks)
		}
		started := time.Now()
		var blockers []string
		var refusal *FailPayoutRefusal
		if err := db.Transaction(func(tx *gorm.DB) error {
			if blockers, err = recoveryBlockers(tx, begun.Hold); err != nil {
				return err
			}
			refusal, err = failPayoutDuringRecovery(tx, payout, network)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > budget {
			t.Errorf("%s: the accept's and Fail payout's checks took %s, over %s", statistics.name, took, budget)
		}
		// 190 of the newest blocks are past the margin: the network counts read, by both doors.
		if said := strings.Join(blockers, "\n"); strings.Contains(said, "the scanner of solana scale") {
			t.Errorf("%s: the accept still waits for the scanner: %s", statistics.name, said)
		}
		if refusal != nil && strings.Contains(refusal.Message, "the scanner of solana scale") {
			t.Errorf("%s: Fail payout still waits for the scanner: %s", statistics.name, refusal.Message)
		}
	}
}
