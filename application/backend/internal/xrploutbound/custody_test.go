package xrploutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury read for its reserve is its custody too, whichever lane reads it: its whole balance at the validated
// ledger.
func TestAReserveReadingRecordsTheTreasurysCustody(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"observer", "payout lane"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			// Nothing due: the read is the treasury's own.
			f.idle(t)
			if err := f.readTreasuryAs(t, lane, &reserveNode{balance: 311_999_890}); err != nil {
				t.Fatalf("read the treasury: %v", err)
			}
			if got := f.custodyOf(t, f.assetID); got != "901/311.99989/node/true" {
				t.Fatalf("custody = %s, want 901/311.99989/node/true", got)
			}
		})
	}
}

// Reads the treasury as the lane named does it: the observer where no payout lane runs, else the payout lane.
func (f *fixture) readTreasuryAs(t *testing.T, lane string, node Node) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, storeErr := NewStore(runtime)
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		if lane == "observer" {
			observer, observerErr := NewReserveObserver(store, node, treasuryAddress, []uuid.UUID{f.blockchainID})
			if observerErr != nil {
				t.Fatal(observerErr)
			}
			err = observer.Refresh(context.Background())
			return
		}
		worker, workerErr := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: "xrpl-custody", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: LeaseDuration, LedgerWindow: 20, FeeDrops: testFeeDrops,
		})
		if workerErr != nil {
			t.Fatal(workerErr)
		}
		err = worker.ProcessNext(context.Background())
	})
	return err
}

// position/balance/source/no block hash, or "none".
func (f *fixture) custodyOf(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE((
		    SELECT position || '/' || trim_scale(treasury_balance) || '/' || source || '/' || (block_hash IS NULL)
		      FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?), 'none')`,
		f.blockchainID, assetID)
}
