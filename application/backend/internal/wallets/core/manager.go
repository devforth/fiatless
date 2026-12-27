package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/wallets/walletmgr"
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

// Reserves the next index, derives it and writes its wallets row, all on tx: a rolled-back caller issued nothing.
func (m *Manager[W]) CreateWallet(ctx context.Context, tx *gorm.DB, id uuid.UUID) (W, error) {
	var zero W
	if ctx == nil || tx == nil {
		return zero, errors.New("wallet creation needs a context and a transaction")
	}
	if id == uuid.Nil {
		return zero, errors.New("wallet id is required")
	}
	metaID, err := m.metaID()
	if err != nil {
		return zero, err
	}
	mainWallet, err := m.d.Derive(0)
	if err != nil {
		return zero, err
	}
	// The row lock of this increment is what keeps two concurrent creations off one index.
	index, err := repositories.NewSQLWalletMetaRepository(tx).IncrementLastIndex(
		ctx, m.d.BlockchainID, m.d.AddressOf(mainWallet))
	if err != nil {
		return zero, err
	}
	wallet, err := m.d.Derive(index)
	if err != nil {
		return zero, err
	}
	record := &models.Wallet{
		ID:              id,
		Address:         m.d.AddressOf(wallet),
		DerivationIndex: index,
		DerivationPath:  m.d.DerivationPath(index),
		MetaID:          metaID,
	}
	if err := repositories.NewSQLWalletRepository(tx).CreateWallet(ctx, record); err != nil {
		return zero, fmt.Errorf("persist wallet: %w", err)
	}
	if err := judgePendingPaymentsNaming(tx.WithContext(ctx), m.d.BlockchainID, record.Address); err != nil {
		return zero, fmt.Errorf("judge the pending payments that name wallet %s: %w", record.Address, err)
	}
	// Kept outside the database: after a restore, the highest index here is what the console's Raise takes.
	applog.L().Info("deposit address issued", "blockchain_id", m.d.BlockchainID, "index", index, "wallet_id", id)
	return wallet, nil
}

// The network's pending payments that name address as sender (idx_chain_transactions_pending_sender) or in an effect,
// each locked while its state is read, so no confirmation commits a verdict the judgement would then overwrite. One
// another session holds is skipped, never waited for: its old verdict stays, so the console may list our own transfer as
// a customer's until a batch writes the payment again or it confirms. The merchant API never does.
const pendingPaymentsNaming = `
	SELECT payment.id
	  FROM (SELECT payment.id FROM chain_transactions AS payment
	         WHERE payment.blockchain_id = @network AND payment.state IN ('detected', 'confirming')
	           AND payment.sender_address IS NOT NULL AND lower(payment.sender_address) = lower(@address)
	        UNION
	        SELECT event.chain_transaction_id
	          FROM chain_assets AS asset
	         CROSS JOIN LATERAL (
	               SELECT effect.event_id FROM chain_effects AS effect
	                WHERE effect.chain_asset_id = asset.id AND effect.address IN (@address, lower(@address))
	               OFFSET 0) AS effect
	         CROSS JOIN LATERAL (
	               SELECT event.chain_transaction_id FROM chain_events AS event WHERE event.id = effect.event_id
	               OFFSET 0) AS event
	         WHERE asset.blockchain_id = @network) AS named
	 CROSS JOIN LATERAL (
	       SELECT payment.id FROM chain_transactions AS payment
	        WHERE payment.id = named.id AND payment.state IN ('detected', 'confirming')
	          FOR NO KEY UPDATE SKIP LOCKED) AS payment`

// A payment sent from the new wallet's address is ours from now on: customer_payments shows it as a customer's no more.
func judgePendingPaymentsNaming(tx *gorm.DB, network uuid.UUID, address string) error {
	// A session keeps its first plan, and one made while a table was small scans it whole as it grows.
	for _, setting := range []string{"jit", "enable_seqscan"} {
		if err := tx.Exec("SET LOCAL " + setting + " = off").Error; err != nil {
			return err
		}
	}
	var payments []string
	if err := tx.Raw(pendingPaymentsNaming, sql.Named("network", network), sql.Named("address", address)).
		Scan(&payments).Error; err != nil {
		return err
	}
	for _, setting := range []string{"jit", "enable_seqscan"} {
		if err := tx.Exec("SET LOCAL " + setting + " TO DEFAULT").Error; err != nil {
			return err
		}
	}
	if len(payments) == 0 {
		return nil
	}
	return tx.Exec(sqlfrag.JudgePendingOwnSpends, "{"+strings.Join(payments, ",")+"}").Error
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
	wallet, err := m.d.Derive(dbWallet.DerivationIndex)
	if err != nil {
		return zero, err
	}
	if m.d.AddressOf(wallet) != addr {
		return zero, errors.New("stored wallet address does not match its derivation index")
	}
	return wallet, nil
}

func (m *Manager[W]) IsInitialized() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.initialized
}
