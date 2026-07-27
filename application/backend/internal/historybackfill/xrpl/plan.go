package xrpl

import (
	"time"

	"github.com/google/uuid"

	xrpllive "fiatless/internal/chainsync/xrpl/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues XRPL's single history stream inside the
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
// Native is the only standard because it is the only one either side can serve:
// the XRPL decoder emits XRP effects alone, so an issued currency is invisible
// to the import. A wallet requesting one is refused at activation rather than
// reported as synchronised having imported nothing of it.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: xrpllive.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderRippled, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
