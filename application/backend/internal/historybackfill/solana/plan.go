package solana

import (
	"time"

	"github.com/google/uuid"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// No Streams: deposit wallets are probed, and the treasury's history is named uncertifiable.
func EnrollmentPlan(blockchainID uuid.UUID, checkpointMaxAge time.Duration, maxAttempts int) historybackfill.EnrollmentPlan {
	return historybackfill.EnrollmentPlan{
		BlockchainID: blockchainID, CheckpointStream: chainsolana.Stream,
		CheckpointMaxAge: checkpointMaxAge, MaxAttempts: maxAttempts,
	}
}
