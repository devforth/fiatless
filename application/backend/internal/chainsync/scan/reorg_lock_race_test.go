package scan

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Fails its first projection with the database's code, as a rewind that lost a lock race does, then succeeds.
type lockRaceProjector struct {
	code  string
	calls int
}

func (p *lockRaceProjector) ReverseReorgTx(context.Context, *gorm.DB, uuid.UUID, time.Time) error {
	p.calls++
	if p.calls == 1 {
		return fmt.Errorf("lock EVM sweep canonical reorg accounts: %w", &pgconn.PgError{Code: p.code})
	}
	return nil
}

// A deadlock or serialization failure with a concurrent case resolution leaves the chain to the next step; any other
// refusal of the projection still halts it.
func TestARewindThatLosesALockRaceIsRetriedNotHalted(t *testing.T) {
	for _, tc := range []struct {
		code   string
		halted bool
	}{
		{"40P01", false},
		{"40001", false},
		{"23514", true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			projector := &lockRaceProjector{code: tc.code}
			fixture := newScannerFixture(t, 8, projector)
			oldHash, txHash := testHash(811), testHash(812)
			fixture.source.setBlock(transferBlock(2, oldHash, testHash(1), txHash))
			fixture.source.setHeads(2, oldHash)
			if _, err := fixture.scanner.RunOnce(t.Context()); err != nil {
				t.Fatalf("ingest the transaction: %v", err)
			}
			newHash2, hash3 := testHash(813), testHash(814)
			fixture.source.setBlock(emptyBlock(1, testHash(1), testHash(0)))
			fixture.source.setBlock(emptyBlock(2, newHash2, testHash(1)))
			fixture.source.setBlock(emptyBlock(3, hash3, newHash2))
			fixture.source.setHeads(3, hash3)

			_, err := fixture.scanner.RunOnce(t.Context())
			checkpoint := fixture.checkpoint(t)
			if tc.halted {
				if !errors.Is(err, ErrHalted) || checkpoint.HaltReason == nil ||
					*checkpoint.HaltReason != "reorg_projection_failed" {
					t.Fatalf("a refused projection = %v, checkpoint %#v; want it halted", err, checkpoint)
				}
				return
			}
			if err == nil || errors.Is(err, ErrHalted) || checkpoint.HaltedAt != nil {
				t.Fatalf("the lost race = %v, halted at %v; want a failed step and no halt", err, checkpoint.HaltedAt)
			}
			if checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != oldHash || !checkpoint.ScannerStale {
				t.Fatalf("the rolled-back rewind moved the checkpoint: %#v", checkpoint)
			}
			result, err := fixture.scanner.RunOnce(t.Context())
			if err != nil || result.Outcome != OutcomeRewound || projector.calls != 2 {
				t.Fatalf("the next step = %#v, %v after %d projections; want the rewind done on the retry",
					result, err, projector.calls)
			}
		})
	}
}
