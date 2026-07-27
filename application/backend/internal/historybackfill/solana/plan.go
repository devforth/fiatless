package solana

import (
	"time"

	"github.com/google/uuid"

	solanalive "fiatless/internal/chainsync/solana/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues Solana's single history stream inside the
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
// One stream, unlike EVM's two. Etherscan exposes native and token history as
// separate endpoints with separate shapes, so EVM walks them independently;
// this adapter imports whole slots from the node, and a decoded slot yields both
// SOL and SPL at once. Splitting would import every slot twice.
//
// Both standards are listed on the one stream, which is what makes
// history_backfill_job_assets freeze the SPL mints the adapter's token phases
// walk. Token-2022 is deliberately absent: the canonical decoder quarantines
// those mints because confidential transfers are unobservable, so a wallet that
// requested one is refused at activation rather than reported as synchronised
// having imported a zero it could not see.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: solanalive.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderSolanaRPC, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{
					models.AssetStandardNative, models.AssetStandardSolanaSPL,
				},
			},
		},
	}
}
