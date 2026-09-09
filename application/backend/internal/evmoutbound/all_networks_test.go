package evmoutbound

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Production always names its runtime networks: the *ForNetworks methods are
// the only entry points and an empty allowlist is an error. Tests widen to
// every blockchain in the database so a fixture need not thread its network
// ID through each call.
func (s *Store) allNetworkIDs() []uuid.UUID {
	var ids []uuid.UUID
	if err := s.db.Table("blockchains").Pluck("id", &ids).Error; err != nil {
		panic(err)
	}
	return ids
}

func (s *Store) claimAllNetworks(ctx context.Context, owner string, leaseDuration time.Duration) (*Execution, error) {
	return s.ClaimForNetworks(ctx, owner, leaseDuration, s.allNetworkIDs())
}

func (s *Store) claimReconciliationAllNetworks(ctx context.Context, owner string, leaseDuration time.Duration) (ReconciliationLease, error) {
	return s.ClaimReconciliationForNetworks(ctx, owner, leaseDuration, s.allNetworkIDs())
}

func (s *Store) recoverExpiredPreparedAttemptAllNetworks(ctx context.Context, recoveredBy string) error {
	return s.RecoverExpiredPreparedAttemptForNetworks(ctx, recoveredBy, s.allNetworkIDs())
}

func (s *Store) recoverExpiredUnsignedClaimAllNetworks(ctx context.Context, actor string) error {
	return s.RecoverExpiredUnsignedClaimForNetworks(ctx, actor, s.allNetworkIDs())
}

func (s *Store) processNextCanonicalWithdrawalAllNetworks(ctx context.Context, workerID string) (CanonicalSettlementResult, error) {
	return s.ProcessNextCanonicalWithdrawalForNetworks(ctx, workerID, s.allNetworkIDs())
}
