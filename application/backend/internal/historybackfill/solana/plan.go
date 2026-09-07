package solana

import (
	"time"

	"github.com/google/uuid"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// ActivationPlan enqueues Solana's single history stream inside the
// wallet-allocation transaction. Its (provider, stream) must equal the
// adapter's Key() exactly: a row no adapter serves is never claimed and the
// wallet stays 'pending' forever with no error. Both standards share the
// stream (a decoded slot yields SOL and SPL at once); Token-2022 is absent
// because its confidential transfers are unobservable.
//
// addressIndexRetentionAttested is Config.AddressIndexRetentionAttested: only
// with it does requireTrustworthyFloor admit an address that has no floor, so
// only with it is the main wallet enrolled rather than recorded uncertifiable.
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
