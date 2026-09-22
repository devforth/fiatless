package solana

import (
	"time"

	"github.com/google/uuid"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// Provider and Stream must match the adapter's Key(), or the wallet stays 'pending' forever, silently.
// Token-2022 is absent: confidential transfers are unobservable.
func ActivationPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
	addressIndexRetentionAttested bool,
) historybackfill.ActivationPlan {
	return historybackfill.ActivationPlan{
		BlockchainID: blockchainID, CheckpointStream: chainsolana.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		CertifiesPreexistingAddresses: addressIndexRetentionAttested,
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
