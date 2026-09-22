package evmsweep

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// normalizeExecutionError must not fold the "nothing to release" sentinels into ErrExecutionConflict.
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
