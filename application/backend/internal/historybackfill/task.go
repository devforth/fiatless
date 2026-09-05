package historybackfill

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// DrainWithEnrollment is the whole body of a chain's history task: one bounded
// pre-cutover enrollment pass, then one page of import work. Without
// enrollment every pre-existing address stays 'pending' and unsweepable
// forever. The two errors are joined, not short-circuited: one wallet that
// cannot be enrolled must not starve every other wallet's pages.
func DrainWithEnrollment(
	ctx context.Context,
	db *gorm.DB,
	enqueuer *ActivationEnqueuer,
	worker *Worker,
	blockchainIDs []uuid.UUID,
	limit int,
) error {
	if db == nil || enqueuer == nil || worker == nil {
		return errors.New("history lane requires a database, an activation enqueuer and a worker")
	}
	_, enrollErr := enqueuer.EnqueueExistingWallets(ctx, db, blockchainIDs, limit)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return errors.Join(enrollErr, worker.ProcessNext(ctx))
}
