package tron

import (
	"time"

	"github.com/google/uuid"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Provider and Stream must match the adapter's Key(), or the wallet stays 'pending' forever, silently.
func EnrollmentPlan(
	blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int,
) historybackfill.EnrollmentPlan {
	return historybackfill.EnrollmentPlan{
		BlockchainID: blockchainID, CheckpointStream: chaintron.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
		// Without a floor a walk waits for Tronscan's tip to reach H and is held to its row
		// count (TRC-20: only its 10,000-row ceiling).
		CertifiesPreexistingAddresses: true,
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
