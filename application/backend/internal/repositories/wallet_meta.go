package repositories

import (
	"context"
	"fiatless/internal/models"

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

// A single UPDATE ... RETURNING, so concurrent callers never get the same index. It holds the binding of the treasury it
// derives from: a re-bind commits first and leaves the old seed no index, or finds the address this one issues.
func (r *SQLWalletMetaRepository) IncrementLastIndex(ctx context.Context, blockchainID uuid.UUID, treasury string) (uint32, error) {
	var root models.WalletMeta
	result := r.db.WithContext(ctx).Raw(`
		WITH bound AS (
		    SELECT blockchain_id FROM chain_signer_bindings WHERE blockchain_id = ? AND main_address = ? FOR KEY SHARE
		)
		UPDATE wallet_meta AS root SET last_index = root.last_index + 1
		  FROM bound WHERE root.blockchain_id = bound.blockchain_id
		RETURNING root.last_index`, blockchainID, treasury).Scan(&root)
	if result.Error != nil {
		return 0, wrap("increment last index", result.Error)
	}
	if result.RowsAffected == 0 {
		return 0, wrap("increment last index", gorm.ErrRecordNotFound)
	}
	return root.LastIndex, nil
}
