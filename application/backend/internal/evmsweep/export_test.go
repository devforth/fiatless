package evmsweep

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A Tron network whose token sweep ran to settlement on live policies, for the routes' tests.
type SettledSweepFixture struct {
	DB         *gorm.DB
	NetworkID  uuid.UUID
	TokenAsset uuid.UUID
	SettledAt  time.Time
}

func NewSettledSweepFixture(t *testing.T) *SettledSweepFixture {
	t.Helper()
	f := newTronTRC20SweepFixture(t)
	f.composeLive(t)
	f.reserve(t)
	f.finishReservedSweep(t)
	var settledAt time.Time
	if err := f.db.Raw(`SELECT updated_at FROM evm_sweep_items WHERE id = ?`, f.itemID(t)).
		Scan(&settledAt).Error; err != nil {
		t.Fatal(err)
	}
	return &SettledSweepFixture{DB: f.db, NetworkID: f.blockchainID, TokenAsset: f.tokenAsset, SettledAt: settledAt}
}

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

// NewPendingDepositConsoleFixture is the Tron lane over a wallet that has received nothing yet: deposit sends it a
// pending transfer the node already shows, confirm runs the confirmation worker.
func NewPendingDepositConsoleFixture(t *testing.T) (*ConsoleSweepFixture, func(trx string), func()) {
	t.Helper()
	lane := newTronNewsLane(t, "0.000001")
	fixture := &ConsoleSweepFixture{
		DB: lane.db, NetworkID: lane.blockchainID, NativeAsset: lane.nativeAsset, DepositID: lane.depositID,
		Treasury: lane.seed.treasuryAddress, Owner: lane.seed.owner, Worker: lane.worker, Store: lane.planner,
	}
	deposit := func(trx string) {
		lane.pendingDeposit(t, lane.nativeAsset, trx)
		lane.holds(trx)
	}
	return fixture, deposit, func() { lane.confirmAll(t) }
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
