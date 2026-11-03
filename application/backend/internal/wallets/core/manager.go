package core

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"

	"fiatless/internal/applog"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/walletmgr"
	"gorm.io/gorm"
)

type Driver[W any] struct {
	Repos          *repositories.Repositories
	BlockchainID   uuid.UUID
	DerivationPath func(index uint32) string
	Derive         func(index uint32) (W, error)
	AddressOf      func(W) string
}

type Manager[W any] struct {
	d Driver[W]

	// Guards initialized and walletsMetaId; readers go through metaID and IsInitialized.
	mu            sync.RWMutex
	initialized   bool
	walletsMetaId *uuid.UUID
}

func New[W any](d Driver[W]) *Manager[W] {
	return &Manager[W]{d: d}
}

func (m *Manager[W]) Init() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.initialized {
		return nil
	}
	mainWallet, err := m.d.Derive(0)
	if err != nil {
		return err
	}
	metaID, err := walletmgr.EnsureInit(context.Background(), m.d.Repos, m.d.BlockchainID, m.d.AddressOf(mainWallet), m.d.DerivationPath(0))
	if err != nil {
		return err
	}
	m.walletsMetaId = &metaID
	m.initialized = true
	return nil
}

// A retry recovers the reserved row instead of allocating a new address; a mismatch fails closed.
func (m *Manager[W]) CreateWalletWithID(ctx context.Context, id uuid.UUID) (W, error) {
	var zero W
	if ctx == nil {
		return zero, errors.New("wallet allocation context is required")
	}
	if id == uuid.Nil {
		return zero, errors.New("wallet allocation id is required")
	}

	metaID, err := m.metaID()
	if err != nil {
		return zero, err
	}
	if existing, err := m.d.Repos.Wallet.GetWalletByID(ctx, id); err == nil {
		return m.recoverReservedWallet(existing, metaID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return zero, fmt.Errorf("load reserved wallet: %w", err)
	}

	mainWallet, err := m.d.Derive(0)
	if err != nil {
		return zero, err
	}
	index, err := walletmgr.IncrementLastAddressIndex(
		ctx,
		m.d.Repos,
		m.d.BlockchainID,
		m.d.AddressOf(mainWallet),
	)
	if err != nil {
		return zero, err
	}
	wallet, err := m.d.Derive(index)
	if err != nil {
		return zero, err
	}
	record := &models.Wallet{
		ID:             id,
		Address:        m.d.AddressOf(wallet),
		Index:          index,
		DerivationPath: m.d.DerivationPath(index),
		MetaID:         metaID,
	}
	if err := m.d.Repos.Wallet.CreateWallet(ctx, record); err != nil {
		// Another lease holder may have won the reserved ID: a skipped index is harmless, a second wallet is not.
		existing, recoveryErr := m.d.Repos.Wallet.GetWalletByID(ctx, id)
		if recoveryErr == nil {
			return m.recoverReservedWallet(existing, metaID)
		}
		return zero, fmt.Errorf("persist reserved wallet: %w", err)
	}
	// Kept outside the database: after a restore, the highest index here is recovery-index-floor's number.
	applog.L().Info("deposit address issued", "blockchain_id", m.d.BlockchainID, "index", index, "wallet_id", id)
	return wallet, nil
}

func (m *Manager[W]) recoverReservedWallet(record *models.Wallet, metaID uuid.UUID) (W, error) {
	var zero W
	if record == nil || record.MetaID != metaID {
		return zero, errors.New("reserved wallet id belongs to a different wallet manager")
	}
	wallet, err := m.d.Derive(record.Index)
	if err != nil {
		return zero, err
	}
	if expected := m.d.AddressOf(wallet); expected != record.Address {
		return zero, errors.New("reserved wallet address does not match its derivation index")
	}
	if expected := m.d.DerivationPath(record.Index); expected != record.DerivationPath {
		return zero, errors.New("reserved wallet path does not match its derivation index")
	}
	return wallet, nil
}

func (m *Manager[W]) metaID() (uuid.UUID, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.initialized {
		return uuid.Nil, errors.New("wallet manager not initialized")
	}
	return *m.walletsMetaId, nil
}

func (m *Manager[W]) GetMainWallet() (W, error) {
	return m.d.Derive(0)
}

// Recorded in the immutable chain_signer_bindings: it must be the path that really derives index 0.
func (m *Manager[W]) MainDerivationPath() string {
	return m.d.DerivationPath(0)
}

func (m *Manager[W]) GetWallet(addr string) (W, error) {
	var zero W
	metaID, err := m.metaID()
	if err != nil {
		return zero, err
	}
	dbWallet, err := m.d.Repos.Wallet.GetWalletByMetadataIDAndAddress(context.Background(), metaID, addr)
	if err != nil {
		mainWallet, err := m.GetMainWallet()
		if err != nil {
			return zero, err
		}
		if m.d.AddressOf(mainWallet) == addr {
			return mainWallet, nil
		}
		return zero, errors.New("wallet not found")
	}
	wallet, err := m.d.Derive(dbWallet.Index)
	if err != nil {
		return zero, err
	}
	if m.d.AddressOf(wallet) != addr {
		return zero, errors.New("stored wallet address does not match its derivation index")
	}
	return wallet, nil
}

func (m *Manager[W]) GetWallets(excludeMainWallet bool) ([]W, error) {
	metaID, err := m.metaID()
	if err != nil {
		return nil, err
	}
	mainWallet, err := m.GetMainWallet()
	if err != nil {
		return nil, err
	}
	mainAddr := m.d.AddressOf(mainWallet)
	dbWallets, err := m.d.Repos.Wallet.GetWalletsByMetadataID(context.Background(), metaID)
	if err != nil {
		return nil, err
	}
	wallets := make([]W, 0, len(dbWallets))
	for _, dbWallet := range dbWallets {
		if excludeMainWallet && dbWallet.Address == mainAddr {
			continue
		}
		wallet, err := m.d.Derive(dbWallet.Index)
		if err != nil {
			return nil, err
		}
		wallets = append(wallets, wallet)
	}
	return wallets, nil
}

func (m *Manager[W]) IsInitialized() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.initialized
}
