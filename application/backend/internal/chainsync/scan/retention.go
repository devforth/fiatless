package scan

import (
	"context"
	"database/sql"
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
	// Batches of the kept blocks a run reads again: a block whose row went away goes within a round of them.
	retentionSweep = 20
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
// witness) stay. Each run goes on from where the last stopped (chain_blocks_retention_cursors).
type Retention struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	stream        string
	maxReorgDepth uint64
	batch         int
	pause         time.Duration
	sweep         int
}

func NewRetention(db *gorm.DB, blockchainID uuid.UUID, stream string, maxReorgDepth uint64) *Retention {
	return &Retention{db: db, blockchainID: blockchainID, stream: stream, maxReorgDepth: maxReorgDepth,
		batch: retentionBatch, pause: retentionPause, sweep: retentionSweep}
}

type Pruned struct {
	Window int64
	// The lowest position kept whole; zero while the network holds no more than its window.
	Floor   int64
	Deleted int64
	// Blocks the prune read and kept because a stored row named them, as it last counted them.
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
	// -1: the network holds no canonical block.
	oldest := int64(-1)
	if bounds.Oldest != nil {
		oldest = *bounds.Oldest
	}
	if bounds.Floor != nil && bounds.Oldest != nil {
		pruned.Floor = *bounds.Floor
		for _, tag := range []*int64{state.Safe, state.Finalized} {
			if tag != nil {
				pruned.Floor = min(pruned.Floor, *tag)
			}
		}
		// The lowest key is computed here: PostgreSQL types a parameter plus one as an integer.
		args := []any{sql.Named("network", r.blockchainID), sql.Named("oldest", oldest), sql.Named("lowest", oldest+1),
			sql.Named("limit", r.batch), sql.Named("floor", pruned.Floor)}
		if err := r.deleteBelow(ctx, args, &pruned); err != nil {
			return pruned, err
		}
	}
	if err := r.count(ctx, oldest, &pruned); err != nil {
		return pruned, fmt.Errorf("count the network's blocks: %w", err)
	}
	retained.Store(r.blockchainID, RetainedBlocks{Window: pruned.Window, Held: pruned.Held, Referenced: pruned.Referenced})
	return pruned, nil
}

// The blocks the prune read and kept, those after where it stopped and the oldest, in one snapshot. The key is bound:
// read from the row inside the count, it planned as a third of the network, a seq scan on fresh statistics.
func (r *Retention) count(ctx context.Context, oldest int64, pruned *Pruned) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var stored struct {
			Kept     int64  `gorm:"column:kept"`
			Position int64  `gorm:"column:examined_position"`
			Hash     string `gorm:"column:examined_hash"`
		}
		if err := tx.Raw(`SELECT kept, examined_position, examined_hash FROM chain_blocks_retention_cursors
			WHERE blockchain_id = ?`, r.blockchainID).Scan(&stored).Error; err != nil {
			return err
		}
		// Nothing read above the oldest block: every block above it comes after the key.
		if stored.Position <= oldest {
			stored.Position, stored.Hash = oldest+1, ""
		}
		var unread int64
		if err := tx.Raw(retentionUnread, sql.Named("network", r.blockchainID), sql.Named("position", stored.Position),
			sql.Named("hash", stored.Hash), sql.Named("oldest", oldest)).Scan(&unread).Error; err != nil {
			return err
		}
		pruned.Referenced, pruned.Held = stored.Kept, stored.Kept+unread
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

const retentionUnread = `
	SELECT (SELECT count(*) FROM chain_blocks AS block
	         WHERE block.blockchain_id = @network AND block.block_hash IS NOT NULL
	           AND (block.position, block.block_hash) > (@position, @hash))
	     + (SELECT count(*) FROM chain_blocks AS block
	         WHERE block.blockchain_id = @network AND block.block_hash IS NOT NULL AND block.position <= @oldest)`

// The blocks that crossed the floor since the last run, then a slice of those it kept, read again from where the last
// slice stopped, so a block whose row went away, or that a page held, goes within a round.
func (r *Retention) deleteBelow(ctx context.Context, args []any, pruned *Pruned) error {
	keep, err := r.keepArms(ctx)
	if err != nil {
		return err
	}
	if err := r.db.WithContext(ctx).Exec(`INSERT INTO chain_blocks_retention_cursors (blockchain_id) VALUES (?)
		ON CONFLICT (blockchain_id) DO NOTHING`, r.blockchainID).Error; err != nil {
		return fmt.Errorf("keep where the network's prune stops: %w", err)
	}
	cut, err := r.pass(ctx, batchStatement(false, keep), args, 0, pruned)
	if err != nil {
		return err
	}
	pruned.More = cut
	_, err = r.pass(ctx, batchStatement(true, keep), args, r.sweep, pruned)
	return err
}

// Batches until one comes back short, most of them (0: no limit), or the run's margin; true when time cut it short.
func (r *Retention) pass(ctx context.Context, statement string, args []any, most int, pruned *Pruned) (bool, error) {
	for batches := 0; most == 0 || batches < most; batches++ {
		if batches > 0 {
			select {
			case <-ctx.Done():
				return true, nil
			case <-time.After(r.pause):
			}
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < retentionMargin {
			return true, nil
		}
		var batch struct{ Scanned, Deleted int64 }
		run := func() error { return r.db.WithContext(ctx).Raw(statement, args...).Scan(&batch).Error }
		err := run()
		var database *pgconn.PgError
		// A row that named a candidate after this batch read its keys, refused by a NO ACTION (23503) or RESTRICT
		// (23001) key: the next read sees it and keeps the block.
		if errors.As(err, &database) && (database.Code == "23503" || database.Code == "23001") {
			err = run()
		}
		if err != nil {
			return false, fmt.Errorf("delete the network's blocks below position %d: %w", pruned.Floor, err)
		}
		pruned.Deleted += batch.Deleted
		if batch.Scanned < int64(r.batch) {
			return false, nil
		}
	}
	return false, nil
}

// One batch by (position, block_hash), uq_chain_blocks_hashed_identity's order, after the network's stored key. The
// row comparison alone bounds the scan from below: beside a scalar bound the scan seeks on that and filters this, so
// each batch would read again from the oldest block. The network's row is locked first: two replicas take turns.
func batchStatement(sweep bool, keep []string) string {
	key, upper, floor := "examined", "AND block.position < @floor", ""
	moved := `examined_position = last.position, examined_hash = last.block_hash,
	           kept = retention.kept + counted.scanned - counted.deleted
	      FROM counted JOIN last ON true`
	if sweep {
		// Up to where the frontier stopped, deleting only below the floor: a tag bound lower since keeps its blocks.
		key, floor = "swept", "block.position < @floor AND "
		upper = `AND (block.position, block.block_hash) <= ((SELECT examined_position FROM state),
	                                                         (SELECT examined_hash FROM state))`
		// A short batch ends the round: the next starts at the oldest block, and kept takes the round's count.
		moved = `swept_position = CASE WHEN counted.scanned < @limit THEN 0 ELSE last.position END,
	           swept_hash = CASE WHEN counted.scanned < @limit THEN '' ELSE last.block_hash END,
	           sweep_kept = CASE WHEN counted.scanned < @limit THEN 0
	                             ELSE retention.sweep_kept + counted.scanned - counted.deleted END,
	           kept = CASE WHEN counted.scanned < @limit THEN retention.sweep_kept + counted.scanned - counted.deleted
	                       ELSE retention.kept END
	      FROM counted LEFT JOIN last ON true`
	}
	return `
	WITH state AS (
	    SELECT CASE WHEN ` + key + `_position > @oldest THEN ` + key + `_position ELSE @lowest END AS position,
	           CASE WHEN ` + key + `_position > @oldest THEN ` + key + `_hash ELSE '' END AS block_hash,
	           examined_position, examined_hash
	      FROM chain_blocks_retention_cursors WHERE blockchain_id = @network FOR UPDATE
	), candidate AS (
	    SELECT block.id, block.position, block.block_hash FROM chain_blocks AS block
	     WHERE block.blockchain_id = @network AND block.block_hash IS NOT NULL
	       AND (block.position, block.block_hash) > ((SELECT position FROM state), (SELECT block_hash FROM state))
	       ` + upper + `
	     ORDER BY block.position, block.block_hash
	     LIMIT @limit
	       FOR UPDATE OF block SKIP LOCKED
	), gone AS (
	    -- By id, so the batch is found by index whatever the planner thinks of the table's size.
	    DELETE FROM chain_blocks AS block
	     WHERE block.id = ANY (ARRAY(SELECT id FROM candidate)) AND ` + floor + strings.Join(keep, " AND ") + `
	    RETURNING block.id
	), last AS (
	    SELECT position, block_hash FROM candidate ORDER BY position DESC, block_hash DESC LIMIT 1
	), counted AS (
	    SELECT (SELECT count(*) FROM candidate) AS scanned, (SELECT count(*) FROM gone) AS deleted
	), moved AS (
	    UPDATE chain_blocks_retention_cursors AS retention SET ` + moved + `
	     WHERE retention.blockchain_id = @network
	)
	SELECT scanned, deleted FROM counted`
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
