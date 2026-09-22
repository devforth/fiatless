package xrpl

import (
	"time"

	"github.com/google/uuid"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// Provider and Stream must match the adapter's Key(), or the wallet stays 'pending' forever, silently.
// Native only: a wallet requesting an issued currency is refused at activation.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: chainxrpl.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		// account_tx is held to its searched range, so an address without a floor is walked like any other.
		CertifiesPreexistingAddresses: true,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderRippled, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
