package xrpl

import (
	"time"

	"github.com/google/uuid"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues XRPL's single history stream inside the
// wallet-allocation transaction. Its (provider, stream) must equal the
// adapter's Key() exactly: a row no adapter serves is never claimed and the
// wallet stays 'pending' forever with no error. Only the native standard is
// planned, so a wallet requesting an issued currency is refused at activation.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: chainxrpl.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderRippled, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
