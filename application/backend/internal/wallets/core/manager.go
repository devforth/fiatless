// Package core holds the generic wallet-manager shared by the account-model
// chains (Tron, Solana, XRPL, and any future chain that fits the HD-wallet
// shape). Each chain instantiates Manager[W, A] with its concrete wallet type W
// and address type A and supplies a Driver with the handful of chain-specific
// operations; everything else — init-once state, atomic index allocation, the
// concurrency-safe metaID read — lives here, once.
package core

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/walletmgr"
	"gorm.io/gorm"
)

// Driver supplies the per-chain specifics the generic Manager needs. W is the
// chain wallet type; A is the chain address type returned by GetAllAddresses.
type Driver[W any, A any] struct {
	Repos        *repositories.Repositories
	BlockchainID uuid.UUID
	// DerivationPath returns the full BIP-style path string recorded for the
	// wallet at the given address index.
	DerivationPath func(index uint32) string
	// Derive builds the chain wallet for the given address index (the former
	// per-chain createWalletWithIndex).
	Derive func(index uint32) (W, error)
	// AddressOf returns a wallet's canonical address string (used for DB lookups
	// and the main-wallet comparison); == wallet.GetAddress().String().
	AddressOf func(W) string
	// ParseAddress parses a stored address string into the chain address type.
	ParseAddress func(string) (A, error)
}

// Manager is the chain-agnostic wallet manager. It is safe for concurrent use:
// Init writes the init-once state under the write lock; every reader takes the
// read lock via metaID/IsInitialized.
type Manager[W any, A any] struct {
	d Driver[W, A]

	// mu guards the init-once state (initialized, walletsMetaId) so a concurrent
	// CreateWallet/GetWallet cannot read it while Init writes it.
	mu            sync.RWMutex
	initialized   bool
	walletsMetaId *uuid.UUID
}

// New builds a Manager from a fully-populated Driver.
func New[W any, A any](d Driver[W, A]) *Manager[W, A] {
	return &Manager[W, A]{d: d}
}

func (m *Manager[W, A]) Init() error {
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

func (m *Manager[W, A]) CreateWallet() (W, error) {
	var zero W
	metaID, err := m.metaID()
	if err != nil {
		return zero, err
	}
	// Atomic index allocation: prevents two concurrent CreateWallet calls from
	// deriving the same deposit address (a gap on later failure is harmless).
	// The uq_wallets_meta_index unique constraint backs this up at the storage
	// layer so a duplicate index can never silently reuse an address.
	newAddressIndex, err := m.incrementLastAddressIndex()
	if err != nil {
		return zero, err
	}
	wallet, err := m.d.Derive(newAddressIndex)
	if err != nil {
		return zero, err
	}
	if err := m.d.Repos.Wallet.CreateWallet(context.Background(), &models.Wallet{
		ID:             uuid.New(),
		Address:        m.d.AddressOf(wallet),
		Index:          newAddressIndex,
		DerivationPath: m.d.DerivationPath(newAddressIndex),
		MetaID:         metaID,
	}); err != nil {
		return zero, err
	}
	return wallet, nil
}

// CreateWalletWithID creates or recovers a wallet using a caller-reserved
// durable identity. Deposit-wallet allocation reserves its command ID before
// doing key derivation; reusing that ID here closes the crash window between
// inserting the legacy wallet row and attaching it to the public resource.
//
// A retry never allocates a new address when the reserved row already exists.
// Recovery fails closed if the ID belongs to another manager or if the stored
// derivation data no longer reproduces the stored address.
func (m *Manager[W, A]) CreateWalletWithID(ctx context.Context, id uuid.UUID) (W, error) {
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
		// Another lease holder may have won the same reserved-ID race after
		// this worker allocated an index. The resulting index gap is harmless;
		// recovering the winner prevents a second wallet for the command.
		existing, recoveryErr := m.d.Repos.Wallet.GetWalletByID(ctx, id)
		if recoveryErr == nil {
			return m.recoverReservedWallet(existing, metaID)
		}
		return zero, fmt.Errorf("persist reserved wallet: %w", err)
	}
	return wallet, nil
}

func (m *Manager[W, A]) recoverReservedWallet(record *models.Wallet, metaID uuid.UUID) (W, error) {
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

// metaID returns the wallet meta id under a read lock, or an error if Init has
// not completed. Reading initialized and walletsMetaId together under the lock
// is what makes the manager safe to use concurrently with Init.
func (m *Manager[W, A]) metaID() (uuid.UUID, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.initialized {
		return uuid.Nil, errors.New("wallet manager not initialized")
	}
	return *m.walletsMetaId, nil
}

func (m *Manager[W, A]) incrementLastAddressIndex() (uint32, error) {
	mainWallet, err := m.d.Derive(0)
	if err != nil {
		return 0, err
	}
	return walletmgr.IncrementLastAddressIndex(context.Background(), m.d.Repos, m.d.BlockchainID, m.d.AddressOf(mainWallet))
}

// GetMainWallet returns the index-0 wallet. It derives from the key only, so it
// needs neither initialization nor the database.
func (m *Manager[W, A]) GetMainWallet() (W, error) {
	return m.d.Derive(0)
}

// MainDerivationPath is the BIP path index 0 was derived at.
//
// It exists so custody provisioning can record the path ALONGSIDE the address
// it produced, rather than a caller reconstructing the path from a coin type
// and hoping the two agree. chain_signer_bindings is immutable by trigger, so a
// path recorded there that does not actually produce the recorded address is a
// permanent lie about where this deployment's funds live — and the only fix is
// a new blockchain UUID.
func (m *Manager[W, A]) MainDerivationPath() string {
	return m.d.DerivationPath(0)
}

// GetWallet resolves a wallet by its address string: it looks up the stored
// index and re-derives, falling back to the main wallet if the address is the
// main wallet's and otherwise reporting "wallet not found".
func (m *Manager[W, A]) GetWallet(addr string) (W, error) {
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

// GetAllAddresses returns every stored deposit address (parsed into the chain
// address type) for this manager's wallet meta.
func (m *Manager[W, A]) GetAllAddresses() ([]A, error) {
	metaID, err := m.metaID()
	if err != nil {
		return nil, err
	}
	wallets, err := m.d.Repos.Wallet.GetWalletsByMetadataID(context.Background(), metaID)
	if err != nil {
		return nil, err
	}
	addresses := make([]A, len(wallets))
	for i, w := range wallets {
		addr, err := m.d.ParseAddress(w.Address)
		if err != nil {
			return nil, err
		}
		addresses[i] = addr
	}
	return addresses, nil
}

// GetWallets returns every stored wallet (re-derived by index), optionally
// excluding the main wallet.
func (m *Manager[W, A]) GetWallets(excludeMainWallet bool) ([]W, error) {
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

// IsInitialized reports whether Init has completed.
func (m *Manager[W, A]) IsInitialized() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.initialized
}
