package evmoutbound

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

func TestWorkerSettleNextScopesCanonicalSettlementToWiredNetwork(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	wiredNetwork := canonicalSettlementBlockchainID(
		t, fixture.broadcast.db, fixture.broadcast.prepared.WithdrawalID,
	)

	unwired := newNetworkScopedWorker(t, fixture.broadcast.store, uuid.New(), "scope-settlement-unwired")
	if err := unwired.SettleNext(t.Context()); err != nil {
		t.Fatalf("settle unwired network: %v", err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusBroadcast, 0, 0, 0, 0)

	wired := newNetworkScopedWorker(t, fixture.broadcast.store, wiredNetwork, "scope-settlement-wired")
	if err := wired.SettleNext(t.Context()); err != nil {
		t.Fatalf("settle wired network: %v", err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)
}

func TestWorkerRecoverExpiredScopesPreparedAttemptToWiredNetwork(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)

	unwired := newNetworkScopedWorker(t, fixture.store, uuid.New(), "scope-prepared-unwired")
	if err := unwired.RecoverExpired(t.Context()); err != nil {
		t.Fatalf("recover prepared attempt for unwired network: %v", err)
	}
	assertRecoveryInitialState(t, fixture)

	wired := newNetworkScopedWorker(t, fixture.store, fixture.blockchainID, "scope-prepared-wired")
	if err := wired.RecoverExpired(t.Context()); err != nil {
		t.Fatalf("recover prepared attempt for wired network: %v", err)
	}
	assertRecoveryDurableState(t, fixture, "scope-prepared-wired", false)
}

func TestWorkerRecoverExpiredScopesUnsignedClaimToWiredNetwork(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 10, unsignedRecoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)

	unwired := newNetworkScopedWorker(t, fixture.store, uuid.New(), "scope-unsigned-unwired")
	if err := unwired.RecoverExpired(t.Context()); err != nil {
		t.Fatalf("recover unsigned claim for unwired network: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "signing", 0)

	wired := newNetworkScopedWorker(t, fixture.store, fixture.blockchainID, "scope-unsigned-wired")
	if err := wired.RecoverExpired(t.Context()); err != nil {
		t.Fatalf("recover unsigned claim for wired network: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)
}

func TestScopedEVMOutboundStoresRejectInvalidNetworkAllowlists(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	invalid := []struct {
		name       string
		networkIDs []uuid.UUID
	}{
		{name: "nil slice", networkIDs: nil},
		{name: "empty slice", networkIDs: []uuid.UUID{}},
		{name: "nil network UUID", networkIDs: []uuid.UUID{uuid.Nil}},
	}

	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if _, err := fixture.store.ProcessNextCanonicalWithdrawalForNetworks(
				t.Context(), "scope-invalid-settlement", test.networkIDs, 0,
			); !errors.Is(err, ErrCanonicalSettlementConflict) {
				t.Fatalf("settlement allowlist error = %v, want %v", err, ErrCanonicalSettlementConflict)
			}
			if err := fixture.store.RecoverExpiredPreparedAttemptForNetworks(
				t.Context(), "scope-invalid-prepared", test.networkIDs,
			); !errors.Is(err, ErrInvalidPreparedRecovery) {
				t.Fatalf("prepared recovery allowlist error = %v, want %v", err, ErrInvalidPreparedRecovery)
			}
			if err := fixture.store.RecoverExpiredUnsignedClaimForNetworks(
				t.Context(), "scope-invalid-unsigned", test.networkIDs,
			); !errors.Is(err, ErrInvalidUnsignedClaimRecovery) {
				t.Fatalf("unsigned recovery allowlist error = %v, want %v", err, ErrInvalidUnsignedClaimRecovery)
			}
		})
	}
}

func newNetworkScopedWorker(t *testing.T, store *Store, networkID uuid.UUID, owner string) *Worker {
	t.Helper()
	worker, err := newWorker(
		store,
		owner,
		2*time.Minute,
		time.Second,
		map[uuid.UUID]Network{
			networkID: {
				Provider: preparationProviderID,
				Node: &fakeOutboundNode{
					nonce: 0, gasPrice: big.NewInt(1_000_000_000),
				},
				Signer: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
				Policy: testOutboundPolicy(),
			},
		},
	)
	if err != nil {
		t.Fatalf("construct network-scoped worker: %v", err)
	}
	return worker
}
