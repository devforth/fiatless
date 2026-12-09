package repositories

import (
	"context"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type SQLWalletMetaRepository struct {
	db *gorm.DB
}

func NewSQLWalletMetaRepository(db *gorm.DB) *SQLWalletMetaRepository {
	return &SQLWalletMetaRepository{
		db: db,
	}
}

// Every writer of a deposit counter takes it, so two replicas must compute it alike: it never changes.
const depositIndexLockKey = `hashtextextended('fiatless:deposit_index:' || ?::text || ':' || ?::text, 0)`

// The networks bound to the seed and path of the network the expression names, that network among them: one seed and
// path derive one address at an index (EVM networks on one seed), so they share one deposit counter.
func depositIndexSharers(network string) string {
	return `SELECT sharer.blockchain_id FROM chain_signer_bindings AS own
		  JOIN chain_signer_bindings AS sharer
		    ON sharer.main_address = own.main_address AND sharer.main_derivation_path = own.main_derivation_path
		 WHERE own.blockchain_id = ` + network
}

// SharedLastIndex is the deposit counter of the network the expression names: the highest last_index on its seed and
// path, its own when it shares none.
func SharedLastIndex(network string) string {
	return `(SELECT max(shared.last_index) FROM wallet_meta AS shared
		 WHERE shared.blockchain_id = ` + network + ` OR shared.blockchain_id IN (` + depositIndexSharers(network) + `))`
}

// LockDepositIndex takes the lock of the network's deposit counter until the transaction ends, and returns the
// networks that share the counter, the network among them.
func LockDepositIndex(tx *gorm.DB, blockchainID uuid.UUID) ([]uuid.UUID, error) {
	var bound struct{ MainAddress, MainDerivationPath string }
	found := tx.Raw(`SELECT main_address, main_derivation_path FROM chain_signer_bindings WHERE blockchain_id = ?`,
		blockchainID).Scan(&bound)
	if found.Error != nil {
		return nil, wrap("read the network's seed", found.Error)
	}
	// Unbound, it issues no address.
	if found.RowsAffected == 0 {
		return []uuid.UUID{blockchainID}, nil
	}
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(`+depositIndexLockKey+`)`, bound.MainAddress,
		bound.MainDerivationPath).Error; err != nil {
		return nil, wrap("lock the seed's deposit index", err)
	}
	// Read under the lock, so a network bound meanwhile is counted.
	var sharers []uuid.UUID
	if err := tx.Raw(depositIndexSharers("?")+` ORDER BY sharer.blockchain_id`, blockchainID).
		Scan(&sharers).Error; err != nil {
		return nil, wrap("read the networks sharing the seed", err)
	}
	return sharers, nil
}

// One index past the network's SharedLastIndex, under LockDepositIndex: no two addresses of one seed share an index
// on any network. It holds the binding of the treasury it derives from: a re-bind commits first and leaves the old
// seed no index, or finds the address this one issues.
func (r *SQLWalletMetaRepository) IncrementLastIndex(ctx context.Context, blockchainID uuid.UUID, treasury string) (uint32, error) {
	db := r.db.WithContext(ctx)
	var bound []uuid.UUID
	if err := db.Raw(`SELECT blockchain_id FROM chain_signer_bindings WHERE blockchain_id = ? AND main_address = ?
		FOR KEY SHARE`, blockchainID, treasury).Scan(&bound).Error; err != nil {
		return 0, wrap("increment last index", err)
	}
	if len(bound) == 0 {
		return 0, wrap("increment last index", gorm.ErrRecordNotFound)
	}
	if _, err := LockDepositIndex(db, blockchainID); err != nil {
		return 0, err
	}
	var root models.WalletMeta
	// The row's own value too: a replica of the previous release bumps it alone.
	result := db.Raw(`
		UPDATE wallet_meta AS root
		   SET last_index = GREATEST(root.last_index, `+SharedLastIndex("root.blockchain_id")+`) + 1
		 WHERE root.blockchain_id = ?
		RETURNING root.last_index`, blockchainID).Scan(&root)
	if result.Error != nil {
		return 0, wrap("increment last index", result.Error)
	}
	if result.RowsAffected == 0 {
		return 0, wrap("increment last index", gorm.ErrRecordNotFound)
	}
	return root.LastIndex, nil
}
