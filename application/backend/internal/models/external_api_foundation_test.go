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

	depositStates := []DepositWalletStatus{
		DepositWalletStatusQueued,
		DepositWalletStatusAllocating,
		DepositWalletStatusActive,
		DepositWalletStatusFailed,
	}
	for _, state := range depositStates {
		if !state.Valid() {
			t.Fatalf("deposit state %q reported invalid", state)
		}
	}
	if DepositWalletStatusQueued.Terminal() || DepositWalletStatusAllocating.Terminal() {
		t.Fatal("non-terminal deposit state reported terminal")
	}
	if !DepositWalletStatusActive.Terminal() || !DepositWalletStatusFailed.Terminal() {
		t.Fatal("terminal deposit state reported non-terminal")
	}

	historyStates := []DepositHistorySyncStatus{
		DepositHistorySyncStatusPending,
		DepositHistorySyncStatusRunning,
		DepositHistorySyncStatusCompleted,
		DepositHistorySyncStatusFailed,
	}
	for _, state := range historyStates {
		if !state.Valid() {
			t.Fatalf("history state %q reported invalid", state)
		}
	}

	withdrawalStates := []WithdrawalStatus{
		WithdrawalStatusQueued,
		WithdrawalStatusSigning,
		WithdrawalStatusBroadcast,
		WithdrawalStatusConfirming,
		WithdrawalStatusConfirmed,
		WithdrawalStatusFailed,
		WithdrawalStatusCancelled,
	}
	for _, state := range withdrawalStates {
		if !state.Valid() {
			t.Fatalf("withdrawal state %q reported invalid", state)
		}
	}
	if WithdrawalStatusQueued.Terminal() || WithdrawalStatusConfirming.Terminal() {
		t.Fatal("non-terminal withdrawal state reported terminal")
	}
	if !WithdrawalStatusConfirmed.Terminal() || !WithdrawalStatusFailed.Terminal() || !WithdrawalStatusCancelled.Terminal() {
		t.Fatal("terminal withdrawal state reported non-terminal")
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
		ProjectTransactionSourceManual,
	} {
		if !source.Valid() {
			t.Fatalf("transaction source %q reported invalid", source)
		}
	}
}
