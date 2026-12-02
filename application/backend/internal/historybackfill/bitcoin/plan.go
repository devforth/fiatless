package bitcoin

import (
	"time"

	"github.com/google/uuid"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// Provider and Stream must match the adapter's Key(), or the wallet stays 'pending' forever, silently.
func EnrollmentPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.EnrollmentPlan {
	return historybackfill.EnrollmentPlan{
		BlockchainID: blockchainID, CheckpointStream: chainbitcoin.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		// Esplora is held to its own row count, so an address without a floor is walked like any other.
		CertifiesPreexistingAddresses: true,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderEsplora, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
