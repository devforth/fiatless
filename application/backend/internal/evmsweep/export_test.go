package evmsweep

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ConsoleSweepFixture exposes the Tron consolidation fixture to package evmsweep_test.
type ConsoleSweepFixture struct {
	DB          *gorm.DB
	NetworkID   uuid.UUID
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
		DB: f.db, NetworkID: f.blockchainID,
		NativeAsset: f.nativeAsset, DepositID: f.depositID,
		Treasury: f.seed.treasuryAddress, Owner: f.seed.owner,
		Worker: f.worker, Store: f.store,
	}
}
