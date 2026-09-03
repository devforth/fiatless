package tron

import (
	"time"

	"github.com/google/uuid"

	tronlive "fiatless/internal/chainsync/tron/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues Tron's single history stream inside the
// wallet-allocation transaction. It is built from the same two constants the
// adapter's Key() is: the worker claims only rows whose (blockchain, provider,
// stream) is a registered adapter key, and a plan naming a stream no adapter
// serves enqueues a row that is never claimed, so the wallet stays 'pending'
// and every sweep query skips it with nothing reporting the mismatch.
//
// One stream carries both standards: a decoded block yields TRX and TRC-20 at
// once, and listing both is what makes history_backfill_job_assets freeze the
// contracts the token discovery walks.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: tronlive.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderTronscan, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{
					models.AssetStandardNative, models.AssetStandardTronTRC20,
				},
			},
		},
	}
}
