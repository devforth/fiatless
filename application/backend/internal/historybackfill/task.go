package historybackfill

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// DrainWithEnrollment is the whole body of a chain's history task: one bounded
// pre-cutover enrollment pass, then one page of import work.
//
// Both halves are here because neither is any use alone. Enrollment without a
// drain fills a queue nothing empties; a drain without enrollment reaches only
// wallets allocated after the canonical cutover, and every deposit address that
// already existed stays at deposit_wallets.history_sync_status = 'pending'
// forever — which the six consolidation queries require to be 'completed', so
// those wallets are permanently unsweepable and nothing anywhere reports it.
//
// The two errors are JOINED rather than short-circuited. A single wallet that
// cannot be enrolled — a requested asset stranded on a superseded allowlist
// revision, say — must not starve the drain of every OTHER wallet's pages,
// which is what returning early on the enrollment error does.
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
