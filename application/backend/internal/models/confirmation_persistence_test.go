package models

import "testing"

func TestConfirmationPersistenceEnums(t *testing.T) {
	t.Parallel()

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
