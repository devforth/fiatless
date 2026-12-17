package scan

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// The fewest of its newest blocks a network keeps, whatever its window.
const minimumRetainedBlocks = 256

const (
	retentionInterval = 10 * time.Minute
	retentionTimeout  = 5 * time.Minute
	// A run starts no batch this close to its end, so the batch and the count after it fit.
	retentionMargin = 30 * time.Second
	retentionBatch  = 5000
	retentionPause  = 100 * time.Millisecond
)

// Twice the deepest rewind the scanner follows plus the confirmations its policy counts: a rewind right after a
// prune still finds its ancestor, and every reader of the confirmed block finds it.
func retentionWindow(maxReorgDepth uint64, confirmations int64) int64 {
	return max(2*(int64(min(maxReorgDepth, math.MaxInt32))+max(confirmations, 0)), minimumRetainedBlocks)
}

// Readers that name a block by position and hash with no key to it, each a pair of that table's columns.
var namedByHash = []struct{ table, position, hash string }{
	{"treasury_custody", "position", "block_hash"},
	{"deposit_gap_incidents", "position", "block_hash"},
	{"deposit_balance_readings", "to_position", "block_hash"},
	{"deposit_balance_readings", "earlier_to_position", "earlier_block_hash"},
}

// Deletes a network's blocks below its window that no stored row names, oldest first and a batch at a time. The
// window's blocks, those from the safe and finalized tags up, and the network's oldest block (nodeLostTheChain's
// witness) stay.
type Retention struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	stream        string
	maxReorgDepth uint64
	batch         int
	pause         time.Duration
}

func NewRetention(db *gorm.DB, blockchainID uuid.UUID, stream string, maxReorgDepth uint64) *Retention {
	return &Retention{db: db, blockchainID: blockchainID, stream: stream, maxReorgDepth: maxReorgDepth,
		batch: retentionBatch, pause: retentionPause}
}

type Pruned struct {
	Window int64
	// The lowest position kept whole; zero while the network holds no more than its window.
	Floor   int64
	Deleted int64
	// Blocks below the floor a stored row names, as far as the run read.
	Referenced int64
	Held       int64
	// The run stopped short of the floor; the next one goes on at once.
	More bool
	// A recovery hold is open: its readers read blocks by time and height around its opening.
	Paused bool
}

// What each network's last prune in this process found, for the metrics.
type RetainedBlocks struct{ Window, Held, Referenced int64 }

var retained sync.Map

func Retained() map[uuid.UUID]RetainedBlocks {
	out := map[uuid.UUID]RetainedBlocks{}
	retained.Range(func(network, blocks any) bool {
		out[network.(uuid.UUID)] = blocks.(RetainedBlocks)
		return true
	})
	return out
}

func (r *Retention) Prune(ctx context.Context) (Pruned, error) {
	var state struct {
		NextPosition  int64  `gorm:"column:next_position"`
		Safe          *int64 `gorm:"column:safe_position"`
		Finalized     *int64 `gorm:"column:finalized_position"`
		Confirmations int64  `gorm:"column:confirmations"`
		Holding       bool   `gorm:"column:holding"`
	}
	found := r.db.WithContext(ctx).Raw(`
		SELECT checkpoint.next_position, checkpoint.safe_position, checkpoint.finalized_position,
		       COALESCE((SELECT policy.required_confirmation_count
		                   FROM confirmation_policy_heads AS head
		                   JOIN confirmation_policies AS policy
		                     ON policy.id = head.policy_id AND policy.version = head.policy_version
		                    AND policy.blockchain_id = head.blockchain_id
		                  WHERE head.blockchain_id = checkpoint.blockchain_id), 0) AS confirmations,
		       public.recovery_hold_open() AS holding
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?`, r.blockchainID, r.stream).Scan(&state)
	if found.Error != nil {
		return Pruned{}, fmt.Errorf("read the checkpoint retention keeps blocks below: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return Pruned{}, nil
	}
	pruned := Pruned{Window: retentionWindow(r.maxReorgDepth, state.Confirmations)}
	if state.Holding {
		pruned.Paused = true
		return pruned, nil
	}
	var bounds struct {
		Floor  *int64 `gorm:"column:floor"`
		Oldest *int64 `gorm:"column:oldest"`
	}
	// Counted in blocks, as the rewind counts its depth: a chain that skips positions keeps as many blocks.
	if err := r.db.WithContext(ctx).Raw(`
		SELECT (SELECT position FROM chain_blocks
		         WHERE blockchain_id = ? AND status = 'canonical' AND position < ?
		         ORDER BY position DESC OFFSET ? LIMIT 1) AS floor,
		       (SELECT min(position) FROM chain_blocks WHERE blockchain_id = ? AND status = 'canonical') AS oldest`,
		r.blockchainID, state.NextPosition, pruned.Window-1, r.blockchainID).Scan(&bounds).Error; err != nil {
		return Pruned{}, fmt.Errorf("find the network's window: %w", err)
	}
	if bounds.Floor != nil && bounds.Oldest != nil {
		pruned.Floor = *bounds.Floor
		for _, tag := range []*int64{state.Safe, state.Finalized} {
			if tag != nil {
				pruned.Floor = min(pruned.Floor, *tag)
			}
		}
		if err := r.deleteBelow(ctx, *bounds.Oldest, &pruned); err != nil {
			return pruned, err
		}
	}
	if err := r.db.WithContext(ctx).Raw(`
		SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND block_hash IS NOT NULL`, r.blockchainID).
		Scan(&pruned.Held).Error; err != nil {
		return pruned, fmt.Errorf("count the network's blocks: %w", err)
	}
	retained.Store(r.blockchainID, RetainedBlocks{Window: pruned.Window, Held: pruned.Held, Referenced: pruned.Referenced})
	return pruned, nil
}

// By (position, block_hash), uq_chain_blocks_hashed_identity's order, from just above the oldest block to the floor.
func (r *Retention) deleteBelow(ctx context.Context, oldest int64, pruned *Pruned) error {
	keep, err := r.keepArms(ctx)
	if err != nil {
		return err
	}
	statement := `
		WITH candidate AS (
		    SELECT id, position, block_hash FROM chain_blocks
		     WHERE blockchain_id = ? AND block_hash IS NOT NULL AND position > ? AND position < ?
		       AND (position, block_hash) > (?, ?)
		     ORDER BY position, block_hash
		     LIMIT ?
		       FOR UPDATE SKIP LOCKED
		), gone AS (
		    -- By id, so the batch is found by index whatever the planner thinks of the table's size.
		    DELETE FROM chain_blocks AS block
		     WHERE block.id = ANY (ARRAY(SELECT id FROM candidate)) AND ` + strings.Join(keep, " AND ") + `
		    RETURNING block.id
		), last AS (
		    SELECT position, block_hash FROM candidate ORDER BY position DESC, block_hash DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM candidate) AS scanned, (SELECT count(*) FROM gone) AS deleted,
		       COALESCE((SELECT position FROM last), 0) AS position, COALESCE((SELECT block_hash FROM last), '') AS block_hash`
	position, hash := oldest, ""
	for {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < retentionMargin {
			pruned.More = true
			return nil
		}
		var batch struct {
			Scanned, Deleted int64
			Position         int64  `gorm:"column:position"`
			Hash             string `gorm:"column:block_hash"`
		}
		run := func() error {
			return r.db.WithContext(ctx).Raw(statement, r.blockchainID, oldest, pruned.Floor, position, hash,
				r.batch).Scan(&batch).Error
		}
		err := run()
		var database *pgconn.PgError
		// A row that named a candidate after this batch read its keys: the next read sees it and keeps the block.
		if errors.As(err, &database) && database.Code == "23503" {
			err = run()
		}
		if err != nil {
			return fmt.Errorf("delete the network's blocks below position %d: %w", pruned.Floor, err)
		}
		pruned.Deleted += batch.Deleted
		pruned.Referenced += batch.Scanned - batch.Deleted
		if batch.Scanned < int64(r.batch) {
			return nil
		}
		position, hash = batch.Position, batch.Hash
		select {
		case <-ctx.Done():
			pruned.More = true
			return nil
		case <-time.After(r.pause):
		}
	}
}

// One NOT EXISTS per foreign key to chain_blocks, read from the catalog each run, so a table a later migration adds
// keeps the blocks it names with no edit here; then the readers that name a block by its hash alone.
func (r *Retention) keepArms(ctx context.Context) ([]string, error) {
	var keep []string
	if err := r.db.WithContext(ctx).Raw(`
		SELECT format('NOT EXISTS (SELECT 1 FROM %s AS named WHERE %s)', reference.conrelid::regclass,
		              string_agg(format('named.%I = block.%I', child.attname, parent.attname), ' AND '
		                         ORDER BY pair.ordinality))
		  FROM pg_constraint AS reference
		 CROSS JOIN LATERAL unnest(reference.conkey, reference.confkey) WITH ORDINALITY AS pair (child, parent, ordinality)
		  JOIN pg_attribute AS child ON child.attrelid = reference.conrelid AND child.attnum = pair.child
		  JOIN pg_attribute AS parent ON parent.attrelid = reference.confrelid AND parent.attnum = pair.parent
		 WHERE reference.contype = 'f' AND reference.confrelid = 'public.chain_blocks'::regclass
		 GROUP BY reference.oid, reference.conrelid
		 ORDER BY reference.oid`).Scan(&keep).Error; err != nil {
		return nil, fmt.Errorf("read the keys that name a block: %w", err)
	}
	if len(keep) == 0 {
		return nil, errors.New("the catalog names no key to chain_blocks; nothing is pruned without one")
	}
	for _, named := range namedByHash {
		keep = append(keep, fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM %s AS named WHERE named.blockchain_id = `+
			`block.blockchain_id AND named.%s = block.position AND named.%s = block.block_hash)`,
			named.table, named.position, named.hash))
	}
	return keep, nil
}

// Optional: a missed run deletes nothing that the next cannot.
func (r *Retention) Task(name string) tasks.Task {
	cycle := retentionInterval
	var more atomic.Bool
	return tasks.Task{
		Name: name, Timeout: retentionTimeout, CycleDelay: &cycle, Optional: true,
		Do: func(ctx context.Context) error {
			pruned, err := r.Prune(ctx)
			more.Store(err == nil && pruned.More)
			if err != nil {
				return err
			}
			applog.L().Info("pruned the network's blocks below its window", "blockchain_id", r.blockchainID,
				"window", pruned.Window, "floor", pruned.Floor, "deleted", pruned.Deleted,
				"referenced", pruned.Referenced, "held", pruned.Held, "more", pruned.More, "paused", pruned.Paused)
			return nil
		},
		Again: more.Load,
	}
}
