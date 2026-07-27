package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TransactionRepository interface {
	CreateTransaction(ctx context.Context, transaction *models.Transaction) error
	// RecordInternalTransfer records a transfer between two tracked wallets (e.g. a
	// sweep) as a signed double-entry; it returns the debit row id.
	RecordInternalTransfer(ctx context.Context, tokenID uuid.UUID, fromAddress, toAddress string, amount, fee decimal.Decimal, txID string) (uuid.UUID, error)
	// RecordWithdrawal records an outflow from a tracked wallet to an external
	// address as a single signed debit; it returns the debit row id.
	RecordWithdrawal(ctx context.Context, tokenID uuid.UUID, fromAddress string, amount, fee decimal.Decimal, txID string) (uuid.UUID, error)
	GetBalance(ctx context.Context, address string, token_id string) (*decimal.Decimal, error)
	GetLastTransactionId(ctx context.Context, address string) (*string, error)
}

type SQLTransactionRepository struct {
	db *gorm.DB
}

func NewSQLTransactionRepository(db *gorm.DB) TransactionRepository {
	return &SQLTransactionRepository{
		db: db,
	}
}

func (r *SQLTransactionRepository) CreateTransaction(ctx context.Context, transaction *models.Transaction) error {
	// Idempotent insert: a duplicate (tx_id, token_id, to_address, amount) — which
	// can arrive from overlapping block scans or concurrent workers — is dropped
	// by the uq_transactions_dedup unique index instead of inflating balances.
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "tx_id"}, {Name: "token_id"}, {Name: "to_address"}, {Name: "amount"},
		},
		DoNothing: true,
	}).Create(transaction).Error
	return wrap("create transaction", err)
}

// RecordInternalTransfer records a fund movement between two tracked wallets
// (e.g. a sweep) as a signed double-entry under one on-chain tx id: a debit on
// the source (negative amount) and a credit on the destination (positive). The
// per-address balance is SUM(amount), so this consistently decreases the source
// and increases the destination. Both rows are written in a single DB
// transaction so a balance can never reflect only half a transfer. Returns the
// debit row id (e.g. to link a sweep record).
func (r *SQLTransactionRepository) RecordInternalTransfer(ctx context.Context, tokenID uuid.UUID, fromAddress, toAddress string, amount, fee decimal.Decimal, txID string) (uuid.UUID, error) {
	debitID := uuid.New()
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		debit := &models.Transaction{
			ID:        debitID,
			TxID:      txID,
			TokenID:   tokenID,
			ToAddress: fromAddress,
			Amount:    amount.Neg(),
			Fee:       fee,
			Type:      models.TransactionTypeWithdraw,
		}
		credit := &models.Transaction{
			ID:        uuid.New(),
			TxID:      txID,
			TokenID:   tokenID,
			ToAddress: toAddress,
			Amount:    amount,
			Fee:       decimal.Zero,
			Type:      models.TransactionTypeDeposit,
		}
		if err := tx.Create(debit).Error; err != nil {
			return err
		}
		return tx.Create(credit).Error
	})
	if err != nil {
		return uuid.Nil, wrap("record internal transfer", err)
	}
	return debitID, nil
}

// RecordWithdrawal records an outflow from a tracked wallet to an external
// (untracked) address as a single signed debit on the source. No credit row is
// written because the destination is not a tracked wallet. Returns the debit row
// id (e.g. to link a sweep record).
func (r *SQLTransactionRepository) RecordWithdrawal(ctx context.Context, tokenID uuid.UUID, fromAddress string, amount, fee decimal.Decimal, txID string) (uuid.UUID, error) {
	debitID := uuid.New()
	debit := &models.Transaction{
		ID:        debitID,
		TxID:      txID,
		TokenID:   tokenID,
		ToAddress: fromAddress,
		Amount:    amount.Neg(),
		Fee:       fee,
		Type:      models.TransactionTypeWithdraw,
	}
	if err := r.db.WithContext(ctx).Create(debit).Error; err != nil {
		return uuid.Nil, wrap("record withdrawal", err)
	}
	return debitID, nil
}

// GetBalance sums the LEGACY wallet ledger and is not a spendable balance.
//
// # It drifts upward, by exactly the gas the wallet has paid
//
// It sums `amount` and never touches `fee`. walletsync.MapTransfer writes the
// transfer value in Amount and gas in Fee, so a spending EVM or Tron wallet's
// total here grows by its cumulative gas — money it does not have. (Bitcoin
// happens to be correct: its Amount is a net of received minus spent, and spent
// already includes the fee.)
//
// # Why that is not fixed by folding Fee in
//
// Two reasons, and both are worse than the drift:
//
//   - WRONG ASSET. A row carries one token_id, but an ERC-20 or TRC-20 transfer
//     pays its fee in the NATIVE asset. Folding it in deducts a native fee from
//     a token balance.
//   - DUPLICATE ROWS. CreateTransaction dedupes ON CONFLICT (tx_id, token_id,
//     to_address, amount) — `amount` is IN the conflict target, and MapTransfer's
//     shapes were built to match what the block scanner and RecordInternalTransfer
//     already write so a swept transfer dedupes against its existing rows.
//     Changing what `amount` means breaks that match and records money twice.
//
// The real fix is a separate native-asset fee row applied consistently across
// MapTransfer, RecordInternalTransfer and the block scanner — one change or
// none — and it belongs to the legacy path, which mainnet no longer admits at
// all (see requireCanonicalOnMainnet).
//
// # What to use instead
//
// The authoritative balance is project_asset_postings summed over
// project_asset_accounts, which records fees as their own effects and is what
// every reservation, sweep and withdrawal reads. This method has no production
// callers and must not acquire one.
func (r *SQLTransactionRepository) GetBalance(ctx context.Context, address string, token_id string) (*decimal.Decimal, error) {
	var balance decimal.Decimal
	err := r.db.WithContext(ctx).Model(&models.Transaction{}).Where("to_address = ? AND token_id = ?", address, token_id).Select("COALESCE(SUM(amount), 0)").Scan(&balance).Error
	if err != nil {
		return nil, wrap("transaction balance", err)
	}

	return &balance, nil
}

func (r *SQLTransactionRepository) GetLastTransactionId(ctx context.Context, address string) (*string, error) {
	var transaction models.Transaction
	err := r.db.WithContext(ctx).Where("to_address = ?", address).Order("created_at DESC").First(&transaction).Error
	if err != nil {
		return nil, wrap("get last transaction id", err)
	}
	return &transaction.TxID, nil
}
