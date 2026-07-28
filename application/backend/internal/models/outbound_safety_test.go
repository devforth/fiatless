package models

import "testing"

func TestOutboundSafetyEnums(t *testing.T) {
	t.Parallel()

	for _, status := range []ProjectAssetAccountStatus{
		ProjectAssetAccountStatusActive,
		ProjectAssetAccountStatusFrozen,
		ProjectAssetAccountStatusClosed,
	} {
		if !status.Valid() {
			t.Fatalf("project asset account status %q reported invalid", status)
		}
	}
	if ProjectAssetAccountStatusActive.Terminal() || !ProjectAssetAccountStatusClosed.Terminal() {
		t.Fatal("project asset account terminal classification is incorrect")
	}

	for _, direction := range []ProjectAssetPostingDirection{
		ProjectAssetPostingDirectionCredit,
		ProjectAssetPostingDirectionDebit,
	} {
		if !direction.Valid() {
			t.Fatalf("posting direction %q reported invalid", direction)
		}
	}
	for _, role := range []ProjectAssetPostingRole{
		ProjectAssetPostingRoleChainEffect,
		ProjectAssetPostingRolePrincipal,
		ProjectAssetPostingRoleNetworkFee,
		ProjectAssetPostingRoleRent,
		ProjectAssetPostingRoleIssuerFee,
		ProjectAssetPostingRoleAdjustment,
		ProjectAssetPostingRoleReversal,
	} {
		if !role.Valid() {
			t.Fatalf("posting role %q reported invalid", role)
		}
	}
	for _, source := range []ProjectAssetPostingSource{
		ProjectAssetPostingSourceChainEffect,
		ProjectAssetPostingSourceWithdrawalSettlement,
		ProjectAssetPostingSourceOperatorAdjustment,
		ProjectAssetPostingSourceReversal,
	} {
		if !source.Valid() {
			t.Fatalf("posting source %q reported invalid", source)
		}
	}

	for _, purpose := range []WithdrawalReservationPurpose{
		WithdrawalReservationPurposePrincipal,
		WithdrawalReservationPurposeNetworkFee,
		WithdrawalReservationPurposeAccountRent,
	} {
		if !purpose.Valid() {
			t.Fatalf("reservation purpose %q reported invalid", purpose)
		}
	}
	for _, status := range []WithdrawalReservationStatus{
		WithdrawalReservationStatusActive,
		WithdrawalReservationStatusConsumed,
		WithdrawalReservationStatusReleased,
	} {
		if !status.Valid() {
			t.Fatalf("reservation status %q reported invalid", status)
		}
	}
	if WithdrawalReservationStatusActive.Terminal() ||
		!WithdrawalReservationStatusConsumed.Terminal() ||
		!WithdrawalReservationStatusReleased.Terminal() {
		t.Fatal("withdrawal reservation terminal classification is incorrect")
	}

	for _, status := range []EVMNonceAllocationStatus{
		EVMNonceAllocationStatusAllocated,
		EVMNonceAllocationStatusSigned,
		EVMNonceAllocationStatusBroadcast,
		EVMNonceAllocationStatusReconciliationRequired,
		EVMNonceAllocationStatusConfirmed,
		EVMNonceAllocationStatusReplaced,
	} {
		if !status.Valid() {
			t.Fatalf("nonce allocation status %q reported invalid", status)
		}
	}
	if EVMNonceAllocationStatusAllocated.Terminal() ||
		!EVMNonceAllocationStatusConfirmed.Terminal() ||
		!EVMNonceAllocationStatusReplaced.Terminal() {
		t.Fatal("nonce allocation terminal classification is incorrect")
	}

	for _, protocol := range []OutboundProtocol{
		OutboundProtocolEVM,
		OutboundProtocolTron,
		OutboundProtocolSolana,
		OutboundProtocolXRPL,
		OutboundProtocolBitcoin,
	} {
		if !protocol.Valid() {
			t.Fatalf("outbound protocol %q reported invalid", protocol)
		}
	}

	for _, status := range []OutboundBroadcastAttemptStatus{
		OutboundBroadcastAttemptStatusStarted,
		OutboundBroadcastAttemptStatusAccepted,
		OutboundBroadcastAttemptStatusRejected,
		OutboundBroadcastAttemptStatusAmbiguous,
	} {
		if !status.Valid() {
			t.Fatalf("broadcast status %q reported invalid", status)
		}
	}
	if OutboundBroadcastAttemptStatusStarted.Terminal() ||
		!OutboundBroadcastAttemptStatusAccepted.Terminal() ||
		!OutboundBroadcastAttemptStatusRejected.Terminal() ||
		!OutboundBroadcastAttemptStatusAmbiguous.Terminal() {
		t.Fatal("broadcast terminal classification is incorrect")
	}

	for _, status := range []OutboundReconciliationStatus{
		OutboundReconciliationStatusPending,
		OutboundReconciliationStatusRunning,
		OutboundReconciliationStatusRetry,
		OutboundReconciliationStatusOperatorAttention,
		OutboundReconciliationStatusResolved,
		OutboundReconciliationStatusCancelled,
	} {
		if !status.Valid() {
			t.Fatalf("reconciliation status %q reported invalid", status)
		}
	}
	if OutboundReconciliationStatusPending.Terminal() ||
		OutboundReconciliationStatusOperatorAttention.Terminal() ||
		!OutboundReconciliationStatusResolved.Terminal() ||
		!OutboundReconciliationStatusCancelled.Terminal() {
		t.Fatal("reconciliation terminal classification is incorrect")
	}

	if ProjectAssetAccountStatus("invalid").Valid() ||
		ProjectAssetPostingDirection("invalid").Valid() ||
		ProjectAssetPostingRole("invalid").Valid() ||
		ProjectAssetPostingSource("invalid").Valid() ||
		WithdrawalReservationPurpose("invalid").Valid() ||
		WithdrawalReservationStatus("invalid").Valid() ||
		EVMNonceAllocationStatus("invalid").Valid() ||
		OutboundProtocol("invalid").Valid() ||
		OutboundBroadcastAttemptStatus("invalid").Valid() ||
		OutboundReconciliationStatus("invalid").Valid() {
		t.Fatal("an invalid outbound safety enum was accepted")
	}
}
