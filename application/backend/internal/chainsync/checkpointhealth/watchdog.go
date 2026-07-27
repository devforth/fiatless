// Package checkpointhealth projects live-scanner failure into persisted
// confirmation snapshots without advancing either scanner or confirmation
// progress.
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

// Result describes durable writes made by one watchdog pass. Stale is true
// when the selected checkpoint required failure projection, including when the
// checkpoint had already been marked stale by a scanner failure.
type Result struct {
	Stale             bool
	CheckpointWrites  int64
	TransactionWrites int64
}

// Watchdog marks a scanner checkpoint and every unresolved transaction for its
// network stale after scanner progress stops. It never makes a stale scanner
// healthy; only a successful scanner commit owns that transition.
type Watchdog struct {
	db               *gorm.DB
	blockchainID     uuid.UUID
	stream           string
	staleAfterMicros int64
}

// NewWatchdog validates and freezes one network/stream health policy.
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
	// PostgreSQL stores these timestamps with microsecond precision. Round a
	// positive sub-microsecond duration up so the configured interval never
	// becomes zero when passed to the database.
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
}

// RunOnce evaluates health using PostgreSQL's wall clock and atomically
// projects a failure into unresolved transaction snapshots. The checkpoint is
// locked before either write so a successful scanner commit cannot interleave
// with the stale decision.
func (w *Watchdog) RunOnce(ctx context.Context) (Result, error) {
	if w == nil || w.db == nil || ctx == nil {
		return Result{}, errors.New("invalid checkpoint health watchdog request")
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
