package evmsweep

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// TestAnIdleExitTickIsNotAnError pins the two "nothing to release" sentinels
// through normalizeExecutionError. Neither was in its list, so the store
// folded both into ErrExecutionConflict and every idle tick of the Tron expiry
// loop and the EVM unpreparable loop reported a failure: a healthy lane that
// failed every poll, which is the mirror image of the silent lane this package
// keeps guarding against, and just as good at hiding a real one.
func TestAnIdleExitTickIsNotAnError(t *testing.T) {
	ctx := context.Background()
	tron := newTronSweepFixture(t)
	if err := tron.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("an idle Tron expiry tick = %v, want nil", err)
	}

	solana := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	networks := []uuid.UUID{solana.blockchainID}
	if _, err := solana.executions.TerminaliseExpiredUnsent(
		ctx, "idle", networks,
	); !errors.Is(err, ErrNoExpiredUnsentExecution) {
		t.Fatalf("an idle expiry pass = %v, want %v", err, ErrNoExpiredUnsentExecution)
	}
	if _, err := TerminaliseExhaustedPreparation(
		ctx, solana.db, "idle", networks,
	); !errors.Is(err, ErrNoExhaustedPreparation) {
		t.Fatalf("an idle unpreparable pass = %v, want %v", err, ErrNoExhaustedPreparation)
	}
}
