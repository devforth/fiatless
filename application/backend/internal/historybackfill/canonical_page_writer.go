package historybackfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// CanonicalPageWriter is the production PageWriter composition seam. It keeps
// the canonical rows in the history store's payload+cursor transaction and
// persists only typed content-conflict evidence after that transaction rolls
// back through PageRollbackHandler.
type CanonicalPageWriter struct {
	writer *canonical.Writer
}

func NewCanonicalPageWriter(writer *canonical.Writer) (*CanonicalPageWriter, error) {
	if writer == nil {
		return nil, errors.New("canonical history page writer requires a canonical SQL writer")
	}
	return &CanonicalPageWriter{writer: writer}, nil
}

func (w *CanonicalPageWriter) WriteHistoryPage(
	ctx context.Context,
	tx *gorm.DB,
	job Job,
	page Page,
) error {
	if w == nil || w.writer == nil || tx == nil {
		return errors.New("canonical history page writer is not initialized")
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		return fmt.Errorf("%w: canonical history payload has type %T, want canonical.Batch", ErrInvalidPage, page.Payload)
	}
	if err := validateCanonicalBatchIdentity(job, batch); err != nil {
		return err
	}
	_, err := w.writer.WriteTx(ctx, tx, batch)
	return err
}

// HandleHistoryPageRollback ignores all ordinary adapter/store errors. A
// canonical content conflict is persisted only after SQLStore has rolled back
// both monetary rows and cursor progress.
func (w *CanonicalPageWriter) HandleHistoryPageRollback(
	ctx context.Context,
	job Job,
	_ Page,
	cause error,
) error {
	if w == nil || w.writer == nil {
		return errors.New("canonical history page writer is not initialized")
	}
	var conflict *canonical.ContentConflictError
	if !errors.As(cause, &conflict) {
		return nil
	}
	if conflict.BlockchainID != job.BlockchainID {
		return fmt.Errorf("%w: conflict network %s differs from history job network %s",
			ErrInvalidPage, conflict.BlockchainID, job.BlockchainID)
	}
	if err := w.writer.PersistConflict(ctx, conflict); err != nil {
		return err
	}
	conflict.Persisted = true
	return nil
}

type canonicalBoundary struct {
	Position *int64 `json:"position"`
}

func validateCanonicalBatchIdentity(job Job, batch canonical.Batch) error {
	if job.ID == uuid.Nil || job.BlockchainID == uuid.Nil || job.AllowlistRevision <= 0 {
		return fmt.Errorf("%w: canonical history job identity is incomplete", ErrInvalidPage)
	}
	if batch.BlockchainID != job.BlockchainID {
		return fmt.Errorf("%w: canonical batch network differs from claimed history job", ErrInvalidPage)
	}
	if batch.AllowlistRevision != job.AllowlistRevision {
		return fmt.Errorf("%w: canonical batch allowlist revision differs from claimed history job", ErrInvalidPage)
	}
	if batch.Source != models.ChainEventSourceIndexer || batch.Status != models.ChainEventStatusObserved {
		return fmt.Errorf("%w: history canonical batch must be an observed indexer batch", ErrInvalidPage)
	}
	if strings.TrimSpace(batch.Provider) != job.Provider || batch.Provider != job.Provider {
		return fmt.Errorf("%w: canonical batch provider differs from claimed history job", ErrInvalidPage)
	}
	var boundary canonicalBoundary
	if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil ||
		boundary.Position == nil || *boundary.Position < 0 {
		return fmt.Errorf("%w: canonical history boundary has no valid position", ErrInvalidBoundary)
	}
	for _, transaction := range batch.Transactions {
		if transaction.Block.ID != nil {
			return fmt.Errorf("%w: public-indexer history cannot supply an authoritative block ID", ErrInvalidPage)
		}
		if transaction.Block.Position < 0 || transaction.Block.Position > *boundary.Position {
			return fmt.Errorf("%w: history transaction position %d exceeds frozen boundary %d",
				ErrInvalidPage, transaction.Block.Position, *boundary.Position)
		}
	}
	return nil
}

var _ PageWriter = (*CanonicalPageWriter)(nil)
var _ PageRollbackHandler = (*CanonicalPageWriter)(nil)
