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
	t.Parallel()
	ctx := context.Background()
	tron := newTronSweepFixture(t)
	for _, exit := range []func(context.Context) error{
		tron.worker.TerminaliseExpired, tron.worker.AdoptLanded, tron.worker.ReleaseUnpreparableSweeps,
	} {
		if moved, err := movedBy(exit); err != nil || moved {
			t.Fatalf("an idle Tron exit tick = %v, moved %t; want nil, not moved", err, moved)
		}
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
