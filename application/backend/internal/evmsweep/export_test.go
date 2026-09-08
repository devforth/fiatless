package evmsweep

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ConsoleSweepFixture is the Tron consolidation fixture, exported for the
// console control-plane test in this directory (package evmsweep_test): a
// provisioned network with a fresh checkpoint, signer binding and runtime
// identity, one active project holding a sweepable deposit wallet with
// completed history, and the lane's real worker whose QueueSessions is what
// the console calls.
type ConsoleSweepFixture struct {
	DB          *gorm.DB
	NetworkID   uuid.UUID
	ProjectID   uuid.UUID
	NativeAsset uuid.UUID
	DepositID   uuid.UUID
	Treasury    string
	Owner       string
	Worker      *TronSweepWorker
	Store       *Store
}

func NewConsoleSweepFixture(t *testing.T) *ConsoleSweepFixture {
	t.Helper()
	f := newTronSweepFixture(t)
	return &ConsoleSweepFixture{
		DB: f.db, NetworkID: f.blockchainID, ProjectID: f.projectID,
		NativeAsset: f.nativeAsset, DepositID: f.depositID,
		Treasury: f.seed.treasuryAddress, Owner: f.seed.owner,
		Worker: f.worker, Store: f.store,
	}
}
