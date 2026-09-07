package bitcoin

import (
	"time"

	"github.com/google/uuid"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues Bitcoin's single history stream inside the
// wallet-allocation transaction. Its (provider, stream) must equal the
// adapter's Key() exactly: a row no adapter serves is never claimed and the
// wallet stays 'pending' forever with no error. Bitcoin has no token standard,
// so one stream carries the one native standard.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: chainbitcoin.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		// The walk reads no floor: Esplora is held to its own row count, so an
		// address with none -- the treasury -- is walked like any other.
		CertifiesPreexistingAddresses: true,
		Streams: []historybackfill.StreamPlan{
			{
				Provider: ProviderEsplora, Stream: StreamHistory,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative},
			},
		},
	}
}
