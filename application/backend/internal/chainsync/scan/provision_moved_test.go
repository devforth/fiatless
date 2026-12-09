package scan

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// Replicas booting at once: another one provisions the checkpoint between this one's node reads and its transaction,
// or its scanner advances it. This one reads the node again against what is there, as a restart would, and composes.
func TestProvisionReadsTheNodeAgainWhenTheCheckpointMovedAfterItsPreflight(t *testing.T) {
	for name, tc := range map[string]struct {
		provisioned bool
		move        func(t *testing.T, fixture provisionFixture)
	}{
		"another replica provisioned it": {move: func(t *testing.T, fixture provisionFixture) {
			if _, err := ProvisionAll(context.Background(), fixture.scanner); err != nil {
				t.Fatalf("the other replica's provisioning: %v", err)
			}
		}},
		"a scanner advanced it": {provisioned: true, move: func(t *testing.T, fixture provisionFixture) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
				SET version = version + 1, updated_at = clock_timestamp() WHERE blockchain_id = ?`, fixture.blockchainID)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newProvisionFixture(t, testutil.NewPostgresDB(t), uuid.New(), 5, 931, true)
			if tc.provisioned {
				if _, err := ProvisionAll(context.Background(), fixture.scanner); err != nil {
					t.Fatalf("provision the checkpoint: %v", err)
				}
			}
			preflights := 0
			results, err := ProvisionAllWithPreflight(context.Background(),
				func(context.Context, []ProvisionBoundary) error {
					preflights++
					if preflights == 1 {
						tc.move(t, fixture)
					}
					return nil
				}, fixture.scanner)
			if err != nil {
				t.Fatalf("provisioning after the checkpoint moved: %v", err)
			}
			if preflights != 2 {
				t.Fatalf("the node was read %d times, want once more after the checkpoint moved", preflights)
			}
			assertProvisionResult(t, results[0], 5)
		})
	}
}
