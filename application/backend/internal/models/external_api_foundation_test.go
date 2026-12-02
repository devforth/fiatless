package models

import "testing"

func TestExternalAPIFoundationEnums(t *testing.T) {
	t.Parallel()

	assetStates := []ChainAssetLifecycleState{
		ChainAssetStatePendingValidation,
		ChainAssetStatePendingBackfill,
		ChainAssetStateActive,
		ChainAssetStateQuarantined,
		ChainAssetStateRejected,
	}
	for _, state := range assetStates {
		if !state.Valid() {
			t.Fatalf("asset state %q reported invalid", state)
		}
	}
	if ChainAssetLifecycleState("unknown").Valid() {
		t.Fatal("unknown asset state reported valid")
	}

	for _, destination := range []WithdrawalDestinationType{
		WithdrawalDestinationAddress,
		WithdrawalDestinationWalletOwner,
		WithdrawalDestinationTokenAccount,
	} {
		if !destination.Valid() {
			t.Fatalf("destination %q reported invalid", destination)
		}
	}
	for _, policy := range []WithdrawalFeePolicy{
		WithdrawalFeePolicySlow,
		WithdrawalFeePolicyNormal,
		WithdrawalFeePolicyFast,
	} {
		if !policy.Valid() {
			t.Fatalf("fee policy %q reported invalid", policy)
		}
	}
	for _, source := range []ProjectTransactionSource{
		ProjectTransactionSourceDeposit,
		ProjectTransactionSourceWithdrawal,
		ProjectTransactionSourceSweep,
	} {
		if !source.Valid() {
			t.Fatalf("transaction source %q reported invalid", source)
		}
	}
	// No writer ever wrote it, and the schema refuses it.
	if ProjectTransactionSource("manual").Valid() {
		t.Fatal("transaction source manual reported valid")
	}
}
