package testutil

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An EVM network with a bound treasury, both assets sweepable, and an active deposit wallet.
type KindFixture struct {
	DB       *gorm.DB
	Network  OutboundAssetFixture
	Treasury string
	Wallet   uuid.UUID
	Address  string
}

func SeedKindFixture(t *testing.T) KindFixture {
	t.Helper()
	db := NewPostgresDB(t)
	network := SeedOutboundAssetFixture(t, db)
	MustExec(t, db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by, change_reason)
		SELECT id, blockchain_id, 1, 'kind-test', 'test' FROM chain_assets WHERE blockchain_id = ?`,
		network.BlockchainID)
	treasury := "0x" + strings.Repeat("7a", 20)
	MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason)
		VALUES (?, 'evm-local', 'bip44', 60, ?, 'm/44''/60''/0''/0/0', now(), 'kind-test', 'test')`,
		network.BlockchainID, treasury)
	f := KindFixture{DB: db, Network: network, Treasury: treasury}
	f.Wallet, f.Address = f.NewWallet(t, "kind-customer")
	return f
}

func (f KindFixture) NewWallet(t *testing.T, externalID string) (uuid.UUID, string) {
	t.Helper()
	wallet := SeedDepositWallet(t, f.DB, f.Network.BlockchainID, externalID, f.Network.TokenAssetID)
	var address string
	if err := f.DB.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, wallet).Scan(&address).Error; err != nil ||
		address == "" {
		t.Fatalf("read the deposit address: %q %v", address, err)
	}
	return wallet, address
}

// One withdrawals row; a nil column stays NULL.
type InternalMove struct {
	Kind        string
	Asset       uuid.UUID
	Destination string
	Wallet      *uuid.UUID
	Source      *string
	MaxFee      *string
	After       *uuid.UUID
	ExternalID  *string
}

func (f KindFixture) SweepFrom(wallet uuid.UUID, address string) InternalMove {
	maxFee := "21000000000000"
	return InternalMove{Kind: "sweep", Asset: f.Network.TokenAssetID, Destination: f.Treasury,
		Wallet: &wallet, Source: &address, MaxFee: &maxFee}
}

func (f KindFixture) Sweep() InternalMove { return f.SweepFrom(f.Wallet, f.Address) }

func (f KindFixture) TopUpTo(address string) InternalMove {
	return InternalMove{Kind: "gas_top_up", Asset: f.Network.NativeAssetID, Destination: address}
}

func (f KindFixture) Payout() InternalMove {
	reference := "order-" + uuid.NewString()
	return InternalMove{Kind: "payout", Asset: f.Network.TokenAssetID,
		Destination: "0x" + strings.Repeat("11", 20), ExternalID: &reference}
}

func (f KindFixture) Insert(db *gorm.DB, move InternalMove) (uuid.UUID, error) {
	id := uuid.New()
	return id, db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, external_id, amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by)
		VALUES (?, ?, ?, ?, ?, ?, ?::numeric, ?, ?, 1, 'address', ?, 'normal', 'queued', now(), 'kind-test')`,
		id, f.Network.BlockchainID, move.Asset, move.Kind, move.Wallet, move.Source, move.MaxFee, move.After,
		move.ExternalID, move.Destination).Error
}

func (f KindFixture) MustInsert(t *testing.T, move InternalMove) uuid.UUID {
	t.Helper()
	id, err := f.Insert(f.DB, move)
	if err != nil {
		t.Fatalf("insert a %s: %v", move.Kind, err)
	}
	return id
}

// A gas top-up and the token sweep that waits on it, in one transaction, as the planner writes them.
func (f KindFixture) InsertPair(wallet uuid.UUID, address string) (topUp, sweep uuid.UUID, err error) {
	err = f.DB.Transaction(func(tx *gorm.DB) error {
		var inserted error
		if topUp, inserted = f.Insert(tx, f.TopUpTo(address)); inserted != nil {
			return inserted
		}
		move := f.SweepFrom(wallet, address)
		move.After = &topUp
		sweep, inserted = f.Insert(tx, move)
		return inserted
	})
	return topUp, sweep, err
}

func (f KindFixture) Fail(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	MustExec(t, f.DB, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'sweep_stale', failure_message = 'kind test',
		       next_attempt_at = NULL, completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id IN ?`, ids)
}

// The row alone, without the commit-time check that a gas top-up's sweep follows it, then rolled back.
func (f KindFixture) InsertAlone(t *testing.T, move InternalMove) error {
	t.Helper()
	var inserted error
	err := f.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_gas_top_up_sweep_guard`).Error; err != nil {
			return err
		}
		_, inserted = f.Insert(tx, move)
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("insert alone: %v", err)
	}
	return inserted
}

// The row with every user trigger off, so only the table's own constraints answer.
func (f KindFixture) InsertUnguarded(t *testing.T, move InternalMove) error {
	t.Helper()
	var inserted error
	err := f.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		_, inserted = f.Insert(tx, move)
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("insert without the guards: %v", err)
	}
	return inserted
}

var errRolledBack = errors.New("rolled back")
