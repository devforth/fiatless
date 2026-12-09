package historybackfill_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// After a prune a page that read a block below the window passes the fence, as one below the scanner's anchor does:
// no rewind reaches it. One that read a block the window holds is still checked, and its page's transaction holds the
// block, so a prune passes it by until the page links it (Bitcoin's page writer does).
func TestAHistoryPageAfterAPruneReadsPastPrunedBlocksAndHoldsTheOnesItRead(t *testing.T) {
	t.Parallel()
	fixture := newEnrollmentFixture(t)
	db := fixture.db
	hash := func(position int64) string { return fmt.Sprintf("0x%064x", position) }
	required, policyID, now := int64(1), uuid.New(), time.Now().UTC()
	mustCreate(t, db, &models.ConfirmationPolicy{
		ID: policyID, BlockchainID: fixture.blockchainID, Version: 1, RequiredConfirmationCount: &required,
		CreatedBy: "pruned-chain-test", ChangeReason: "fence fixture", ActivatedAt: now, CreatedAt: now,
	})
	mustCreate(t, db, &models.ConfirmationPolicyHead{
		BlockchainID: fixture.blockchainID, PolicyID: policyID, PolicyVersion: 1, CreatedAt: now,
	})
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks
		SELECT (jsonb_populate_record(NULL::chain_blocks, jsonb_build_object(
		       'id', gen_random_uuid(), 'blockchain_id', ?::uuid, 'position', position,
		       'block_hash', '0x' || lpad(to_hex(position), 64, '0'),
		       'parent_hash', '0x' || lpad(to_hex(position - 1), 64, '0'),
		       'block_time', to_timestamp(position), 'status', 'canonical', 'finality', 'provisional',
		       'metadata', '{}'::jsonb, 'created_at', now(), 'updated_at', now()))).*
		  FROM generate_series(1::bigint, 400::bigint) AS position`, fixture.blockchainID)
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = 401, last_block_id = block.id, last_block_hash = block.block_hash,
		       observed_position = 400, observed_hash = block.block_hash
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND block.blockchain_id = checkpoint.blockchain_id AND block.position = 400`,
		fixture.blockchainID)
	pruned, err := scan.NewRetention(db, fixture.blockchainID, "live:evm:canonical:v1", 4).Prune(context.Background())
	if err != nil || pruned.Floor != 145 || pruned.Deleted != 143 {
		t.Fatalf("prune = %+v, %v; want blocks 2..144 gone", pruned, err)
	}

	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatal(err)
	}
	page := func(tx *gorm.DB, read ...canonical.BlockReference) error {
		job := historybackfill.Job{ID: uuid.New(), BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
			Provider:            "etherscan_v2",
			FrozenUpperBoundary: historybackfill.Boundary(`{"position": 400, "checkpoint_stream": "live:evm:canonical:v1"}`)}
		return pages.WriteHistoryPage(context.Background(), tx, job, historybackfill.Page{Read: read,
			Payload: canonical.Batch{BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
				Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
				Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional}})
	}
	if err := page(db, canonical.BlockReference{Position: 50, Hash: hash(50)}); err != nil {
		t.Fatalf("a page that read a pruned block was refused: %v", err)
	}
	var refused *historybackfill.SafeError
	err = page(db, canonical.BlockReference{Position: 300, Hash: hash(9_300)})
	if !errors.As(err, &refused) || refused.Code != "history_block_not_canonical" {
		t.Fatalf("a page that read another block at a held height = %v, want history_block_not_canonical", err)
	}

	tx := db.Begin()
	defer tx.Rollback()
	if err := page(tx, canonical.BlockReference{Position: 300, Hash: hash(300)}); err != nil {
		t.Fatalf("a page that read a held block was refused: %v", err)
	}
	err = db.Exec(`SELECT 1 FROM chain_blocks WHERE blockchain_id = ? AND position = 300 FOR UPDATE NOWAIT`,
		fixture.blockchainID).Error
	var locked *pgconn.PgError
	if !errors.As(err, &locked) || locked.Code != "55P03" {
		t.Fatalf("locking the block an open page read = %v, want 55P03: the page holds it", err)
	}
}
