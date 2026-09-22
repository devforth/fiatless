package evmoutbound

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Pins a known gap: an accepted send the node later evicts wedges the signer lane; nothing rebroadcasts it.
// When exact rebroadcast or a nonce-replacement proof lands, flip this to expect the next claim to succeed.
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

	if _, err := fixture.store.ClaimForNetworks(
		t.Context(), "evm-worker", 5*time.Minute, networks); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("claim behind a dropped send = %v, want ErrNoWithdrawal", err)
	}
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
