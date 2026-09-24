package outbound

import (
	"testing"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

// No active account to hold the money is a precondition the lane fails by name, not a signing fault to retry.
func TestAPayoutWithNoActiveAccountIsAnInsufficientBalance(t *testing.T) {
	principalAsset, nativeAsset := uuid.New(), uuid.New()
	lease := Lease{WithdrawalID: uuid.New(), ChainAssetID: principalAsset}
	amount, err := ledger.ParseExactAmount("1")
	if err != nil {
		t.Fatal(err)
	}
	for name, accounts := range map[string]map[uuid.UUID]uuid.UUID{
		"no principal account":  {nativeAsset: uuid.New()},
		"no native fee account": {principalAsset: uuid.New()},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := HoldsFor(accounts, lease, amount, nativeAsset, amount)
			if err == nil || !IsInsufficientBalance(err) {
				t.Fatalf("HoldsFor = %v, want an insufficient balance", err)
			}
		})
	}
	principal, fee, err := HoldsFor(
		map[uuid.UUID]uuid.UUID{principalAsset: uuid.New(), nativeAsset: uuid.New()},
		lease, amount, nativeAsset, amount)
	if err != nil || principal.AssetID != principalAsset || fee.AssetID != nativeAsset {
		t.Fatalf("HoldsFor with both accounts = %+v, %+v, %v", principal, fee, err)
	}
}
