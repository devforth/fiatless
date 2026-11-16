package checkpointhealth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrCheckpointUnavailable = errors.New("scanner health checkpoint is unavailable")

type Result struct {
	Stale             bool
	CheckpointWrites  int64
	TransactionWrites int64
}

// Never makes a stale scanner healthy; only a successful scanner commit does.
type Watchdog struct {
	db               *gorm.DB
	blockchainID     uuid.UUID
	stream           string
	staleAfterMicros int64
}

func NewWatchdog(db *gorm.DB, blockchainID uuid.UUID, stream string, staleAfter time.Duration) (*Watchdog, error) {
	if db == nil {
		return nil, errors.New("checkpoint health watchdog requires a database")
	}
	if blockchainID == uuid.Nil {
		return nil, errors.New("checkpoint health watchdog requires a blockchain ID")
	}
	trimmedStream := strings.TrimSpace(stream)
	if trimmedStream == "" || trimmedStream != stream || len(stream) > 100 {
		return nil, errors.New("checkpoint health watchdog requires a canonical checkpoint stream")
	}
	if staleAfter <= 0 {
		return nil, errors.New("checkpoint health watchdog requires a positive stale interval")
	}
	// A sub-microsecond interval must not become zero in the database.
	staleAfterMicros := (staleAfter-1)/time.Microsecond + 1
	return &Watchdog{
		db:               db,
		blockchainID:     blockchainID,
		stream:           stream,
		staleAfterMicros: int64(staleAfterMicros),
	}, nil
}

type checkpointSnapshot struct {
	ID              uuid.UUID `gorm:"column:id"`
	ShouldMarkStale bool      `gorm:"column:should_mark_stale"`
	NeedsWrite      bool      `gorm:"column:needs_write"`
}

// Uses PostgreSQL's clock and writes under the checkpoint lock, taken only when there is something to write: the
// scanner's claim skips a locked checkpoint, so a watchdog that locked it every tick took the scanner's runs.
func (w *Watchdog) RunOnce(ctx context.Context) (Result, error) {
	if w == nil || w.db == nil || ctx == nil {
		return Result{}, errors.New("invalid checkpoint health watchdog request")
	}
	var probe checkpointSnapshot
	read := w.db.WithContext(ctx).Raw(`
		SELECT checkpoint.id, stale.now AS should_mark_stale,
		       stale.now AND (checkpoint.scanner_stale IS NOT TRUE OR EXISTS (
		           SELECT 1 FROM chain_transactions AS transaction
		            WHERE transaction.blockchain_id = checkpoint.blockchain_id
		              AND transaction.state IN ('detected', 'confirming')
		              AND transaction.scanner_stale IS DISTINCT FROM TRUE)) AS needs_write
		  FROM chain_sync_checkpoints AS checkpoint
		 CROSS JOIN LATERAL (SELECT checkpoint.scanner_stale OR
		       checkpoint.halted_at IS NOT NULL OR
		       checkpoint.last_successful_scan_at IS NULL OR
		       checkpoint.last_successful_scan_at <= clock_timestamp() -
		           (?::bigint * INTERVAL '1 microsecond') AS now) AS stale
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?
	`, w.staleAfterMicros, w.blockchainID, w.stream).Scan(&probe)
	if read.Error != nil {
		return Result{}, fmt.Errorf("read scanner health checkpoint: %w", read.Error)
	}
	if read.RowsAffected != 1 || probe.ID == uuid.Nil {
		return Result{}, fmt.Errorf("%w: blockchain %s stream %q", ErrCheckpointUnavailable, w.blockchainID, w.stream)
	}
	if !probe.NeedsWrite {
		return Result{Stale: probe.ShouldMarkStale}, nil
	}

	var result Result
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var checkpoint checkpointSnapshot
		loaded := tx.Raw(`
			SELECT id,
			       scanner_stale OR
			       halted_at IS NOT NULL OR
			       last_successful_scan_at IS NULL OR
			       last_successful_scan_at <= clock_timestamp() -
			           (?::bigint * INTERVAL '1 microsecond') AS should_mark_stale
			FROM chain_sync_checkpoints
			WHERE blockchain_id = ? AND stream = ?
			FOR UPDATE
		`, w.staleAfterMicros, w.blockchainID, w.stream).Scan(&checkpoint)
		if loaded.Error != nil {
			return fmt.Errorf("lock scanner health checkpoint: %w", loaded.Error)
		}
		if loaded.RowsAffected != 1 || checkpoint.ID == uuid.Nil {
			return fmt.Errorf("%w: blockchain %s stream %q", ErrCheckpointUnavailable, w.blockchainID, w.stream)
		}
		result.Stale = checkpoint.ShouldMarkStale
		if !checkpoint.ShouldMarkStale {
			return nil
		}

		checkpointUpdate := tx.Exec(`
			UPDATE chain_sync_checkpoints
			SET scanner_stale = TRUE
			WHERE id = ? AND scanner_stale IS DISTINCT FROM TRUE
		`, checkpoint.ID)
		if checkpointUpdate.Error != nil {
			return fmt.Errorf("mark scanner health checkpoint stale: %w", checkpointUpdate.Error)
		}
		result.CheckpointWrites = checkpointUpdate.RowsAffected

		transactionUpdate := tx.Exec(`
			UPDATE chain_transactions
			SET scanner_stale = TRUE
			WHERE blockchain_id = ?
			  AND state IN ('detected', 'confirming')
			  AND scanner_stale IS DISTINCT FROM TRUE
		`, w.blockchainID)
		if transactionUpdate.Error != nil {
			return fmt.Errorf("project stale scanner into chain transactions: %w", transactionUpdate.Error)
		}
		result.TransactionWrites = transactionUpdate.RowsAffected
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}
