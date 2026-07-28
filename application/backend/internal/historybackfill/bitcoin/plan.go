package bitcoin

import (
	"time"

	"github.com/google/uuid"

	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues Bitcoin's single history stream inside the
// wallet-allocation transaction.
//
// It lives beside the adapter, and is built from the same two constants the
// adapter's Key() is, because the pair has to match EXACTLY for the lane to
// work: the worker claims only rows whose (blockchain, provider, stream) is a
// registered adapter key. A plan naming a stream no adapter serves still
// enqueues a durable row — it is simply never claimed, the wallet stays at
// history_sync_status = 'pending' forever, every sweep query skips it, and
// nothing anywhere errors.
//
// One stream carrying one standard. Bitcoin has no token standard at all, so
// there is nothing here to split the way EVM splits native from ERC-20, and
// nothing for history_backfill_job_assets to freeze beyond the native asset the
// wallet requested.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: bitcoinlive.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderEsplora, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
