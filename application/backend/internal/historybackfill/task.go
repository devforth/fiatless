package historybackfill

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Errors are joined, not short-circuited: one wallet that cannot be enrolled must not starve the rest.
func DrainWithEnrollment(
	ctx context.Context,
	db *gorm.DB,
	enqueuer *EnrollmentEnqueuer,
	worker *Worker,
	blockchainIDs []uuid.UUID,
	limit int,
) error {
	if db == nil || enqueuer == nil || worker == nil {
		return errors.New("history lane requires a database, an enrollment enqueuer and a worker")
	}
	_, enrollErr := enqueuer.EnqueueExistingWallets(ctx, db, blockchainIDs, limit)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return errors.Join(enrollErr, worker.ProcessNext(ctx))
}
