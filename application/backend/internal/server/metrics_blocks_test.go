package server

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// The block gauges read the network's last prune in this process, as the runtime runs it: what it holds, what a row
// names below its window, and the window.
func TestTheBlockGaugesReadEachNetworksLastPrune(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	checkpoint := n.checkpoint(t, 0, time.Minute, false)
	mustSeed(t, db, `
		INSERT INTO chain_blocks
		SELECT (jsonb_populate_record(NULL::chain_blocks, jsonb_build_object(
		       'id', gen_random_uuid(), 'blockchain_id', ?::uuid, 'position', position,
		       'block_hash', '0x' || lpad(to_hex(position), 64, '0'),
		       'parent_hash', '0x' || lpad(to_hex(position - 1), 64, '0'),
		       'block_time', to_timestamp(position), 'status', 'canonical', 'finality', 'provisional',
		       'metadata', '{}'::jsonb, 'created_at', now(), 'updated_at', now()))).*
		  FROM generate_series(1::bigint, ?::bigint) AS position`, n.blockchainID, checkpoint.position-1)
	pruned, err := scan.NewRetention(openRuntimeDatabase(t, db), n.blockchainID, checkpoint.stream, 1).
		Prune(context.Background())
	if err != nil || pruned.Held != 257 {
		t.Fatalf("prune = %+v, %v; want the window and the oldest block held", pruned, err)
	}

	rendered := renderPrometheusText(collectRetainedBlocks())
	network := `{network_id="` + n.blockchainID.String() + `"}`
	requireGauge(t, rendered, "fiatless_chain_blocks"+network, 257, 0)
	requireGauge(t, rendered, "fiatless_chain_blocks_referenced"+network, 0, 0)
	requireGauge(t, rendered, "fiatless_chain_blocks_window"+network, 256, 0)
}
