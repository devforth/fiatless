package models

import "testing"

func TestConfirmationPersistenceEnums(t *testing.T) {
	t.Parallel()

	for _, mode := range []ConfirmationPolicyMode{
		ConfirmationPolicyModeCount,
		ConfirmationPolicyModeSafeTag,
		ConfirmationPolicyModeFinalizedTag,
		ConfirmationPolicyModeCommitment,
		ConfirmationPolicyModeValidated,
	} {
		if !mode.Valid() {
			t.Fatalf("supported confirmation mode %q reported invalid", mode)
		}
	}
	if ConfirmationPolicyMode("invalid").Valid() {
		t.Fatal("invalid confirmation mode reported valid")
	}

	for _, phase := range []ConfirmationPhase{
		ConfirmationPhasePending,
		ConfirmationPhaseIncluded,
		ConfirmationPhaseSafe,
		ConfirmationPhaseProcessed,
		ConfirmationPhaseConfirmed,
		ConfirmationPhaseFinalized,
		ConfirmationPhasePendingValidation,
		ConfirmationPhaseValidated,
	} {
		if !phase.Valid() {
			t.Fatalf("supported confirmation phase %q reported invalid", phase)
		}
	}
	if ConfirmationPhase("invalid").Valid() {
		t.Fatal("invalid confirmation phase reported valid")
	}

	for _, state := range []ChainTransactionState{
		ChainTransactionStateDetected,
		ChainTransactionStateConfirming,
		ChainTransactionStateConfirmed,
		ChainTransactionStateReverted,
	} {
		if !state.Valid() {
			t.Fatalf("supported chain transaction state %q reported invalid", state)
		}
	}
	if ChainTransactionState("invalid").Valid() {
		t.Fatal("invalid chain transaction state reported valid")
	}
}
