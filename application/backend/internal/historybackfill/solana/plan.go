package solana

import (
	"time"

	"github.com/google/uuid"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Provider and Stream must match the adapter's Key(), or the wallet stays 'pending' forever, silently.
// Token-2022 is absent: confidential transfers are unobservable.
func EnrollmentPlan(blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int) historybackfill.EnrollmentPlan {
	return historybackfill.EnrollmentPlan{
		BlockchainID: blockchainID, CheckpointStream: chainsolana.Stream,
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
