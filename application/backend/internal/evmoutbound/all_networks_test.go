package evmoutbound

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Test-only: production must name its networks, and an empty allowlist is an error.
func (s *Store) allNetworkIDs() []uuid.UUID {
	var ids []uuid.UUID
	if err := s.db.Table("blockchains").Pluck("id", &ids).Error; err != nil {
		panic(err)
	}
	return ids
}

// A claim whose own lease lapsed before it returned rolled back whole: a host that slow claims again, with a longer lease.
func (s *Store) claimAllNetworks(ctx context.Context, owner string, leaseDuration time.Duration) (*Execution, error) {
	for {
		execution, err := s.ClaimForNetworks(ctx, owner, leaseDuration, s.allNetworkIDs())
		if !errors.Is(err, ErrLeaseLost) || leaseDuration > time.Minute {
			return execution, err
		}
		leaseDuration *= 2
	}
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
	return s.ProcessNextCanonicalWithdrawalForNetworks(ctx, workerID, s.allNetworkIDs(), 0)
}
