package evmoutbound

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestAnAcceptedEVMSendThatIsNeverIncludedWedgesTheSignerLane is the pin for
// the EVM half of the accepted-then-dropped defect, as it stands.
//
// An accepted send moves the withdrawal to `broadcast` and its nonce
// allocation to `broadcast`, and both stay there until settlement finds the
// hash on the ingested chain. A transaction the node accepted and then evicted
// — a pool full at its fee, a restart, a base fee that rose past
// max_fee_per_gas — never arrives, and every loop steps over it: crash
// recovery reads `signing`, reconciliation reads cases and the only writers of
// a case are an ambiguous or deferred send, settlement joins on the hash. The
// claim then refuses every later withdrawal on the network, because the
// signer lane admits one non-terminal allocation at a time.
//
// There is no proof of absence to release on: the signed bytes are valid for
// as long as the account nonce stays at theirs, and anyone holding them can
// broadcast them again. The correct recovery is therefore an exact
// rebroadcast — the reconciliation lane's own move — opened for an accepted
// attempt whose hash the node no longer returns after a policy horizon, with
// the lifecycle validators taught that the withdrawal is already `broadcast`.
// A nonce that advanced past the transaction's under a different hash is the
// one absence proof, and it ends the allocation as `replaced`. Neither exists
// yet; when they do, this test flips and must be rewritten to expect the
// second withdrawal to be claimable after the first is rebroadcast or replaced.
func TestAnAcceptedEVMSendThatIsNeverIncludedWedgesTheSignerLane(t *testing.T) {
	fixture := seedBroadcastFixture(t)
	if err := fixture.store.AcceptBroadcast(
		t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
		t.Fatalf("accept the broadcast: %v", err)
	}
	blockchainID := canonicalSettlementBlockchainID(t, fixture.db, fixture.prepared.WithdrawalID)
	networks := []uuid.UUID{blockchainID}
	var assetID uuid.UUID
	if err := fixture.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`,
		fixture.prepared.WithdrawalID).Row().Scan(&assetID); err != nil {
		t.Fatalf("read the withdrawal asset: %v", err)
	}
	second := createStoreWithdrawal(t, fixture.db, storeFixture{
		blockchainID: blockchainID, tokenAssetID: assetID,
	})

	// The wedge: nothing later on this network can be claimed.
	if _, err := fixture.store.ClaimForNetworks(
		t.Context(), "evm-worker", 5*time.Minute, networks); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("claim behind a dropped send = %v, want ErrNoWithdrawal", err)
	}
	// And nothing resolves the dropped send itself.
	if err := fixture.store.RecoverExpiredPreparedAttemptForNetworks(
		t.Context(), "evm-worker", networks); err != nil {
		t.Fatalf("prepared-attempt recovery = %v, want nothing to do", err)
	}
	if err := fixture.store.RecoverExpiredUnsignedClaimForNetworks(
		t.Context(), "evm-worker", networks); err != nil {
		t.Fatalf("unsigned-claim recovery = %v, want nothing to do", err)
	}
	if _, err := fixture.store.ClaimReconciliationForNetworks(
		t.Context(), "evm-worker", time.Minute, networks); !errors.Is(err, ErrNoReconciliationWork) {
		t.Fatalf("reconciliation claim = %v, want ErrNoReconciliationWork", err)
	}
	if _, err := fixture.store.ProcessNextCanonicalWithdrawalForNetworks(
		t.Context(), "evm-worker", networks); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("settlement = %v, want ErrNoCanonicalWithdrawal", err)
	}

	var state struct {
		WithdrawalStatus string `gorm:"column:withdrawal_status"`
		AllocationStatus string `gorm:"column:allocation_status"`
		ActiveHolds      int64  `gorm:"column:active_holds"`
		SecondStatus     string `gorm:"column:second_status"`
	}
	if err := fixture.db.Raw(`
		SELECT withdrawal.status AS withdrawal_status,
		       allocation.status AS allocation_status,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS active_holds,
		       (SELECT status FROM withdrawals WHERE id = ?) AS second_status
		  FROM withdrawals AS withdrawal
		  JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = withdrawal.id
		 WHERE withdrawal.id = ?
	`, second, fixture.prepared.WithdrawalID).Scan(&state).Error; err != nil {
		t.Fatalf("read the wedge: %v", err)
	}
	if state.WithdrawalStatus != "broadcast" || state.AllocationStatus != "broadcast" ||
		state.ActiveHolds != 2 || state.SecondStatus != "queued" {
		t.Fatalf("wedge = %+v, want the dropped send parked in broadcast with both holds and the second withdrawal queued", state)
	}
}
