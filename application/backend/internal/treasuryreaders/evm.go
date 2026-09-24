package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/tasks"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Both reads name the block by hash with requireCanonical, so a block off the node's chain is refused.
type EVMNode interface {
	BalanceAtCanonicalHash(ctx context.Context, account common.Address, blockHash common.Hash) (*big.Int, error)
	ERC20BalanceAtCanonicalHash(
		ctx context.Context, account, contract common.Address, blockHash common.Hash) (*big.Int, error)
}

var ErrNothingFinalized = errors.New("the scanner holds no finalized block to read the treasury at")

func EVMTaskName(networkID uuid.UUID) string {
	return "canonical-evm-treasury-custody-" + networkID.String()
}

func EVM(db *gorm.DB, networkID uuid.UUID, node EVMNode) tasks.Task {
	return task(EVMTaskName(networkID), func(ctx context.Context) error {
		return readEVM(ctx, db, networkID, node)
	})
}

// At the scanner's newest finalized canonical block, so the reading is state no reorg can move.
func readEVM(ctx context.Context, db *gorm.DB, networkID uuid.UUID, node EVMNode) error {
	var blocks []struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT block.position, block.block_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block
		    ON block.blockchain_id = checkpoint.blockchain_id AND block.status = 'canonical'
		   AND block.position = LEAST(checkpoint.next_position - 1, checkpoint.finalized_position)
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.finalized_position IS NOT NULL AND `+liveStream,
		networkID).Scan(&blocks).Error; err != nil {
		return fmt.Errorf("find the EVM block to read the treasury at: %w", err)
	}
	if len(blocks) != 1 {
		return ErrNothingFinalized
	}
	treasury, assets, err := loadTreasury(ctx, db, networkID, "evm_erc20", "contract_address")
	if err != nil || len(assets) == 0 {
		return err
	}
	if !common.IsHexAddress(treasury) {
		return fmt.Errorf("the EVM treasury %q is not an address", treasury)
	}
	holder, block := common.HexToAddress(treasury), blocks[0]
	var failed []error
	for _, asset := range assets {
		var balance *big.Int
		if asset.Native {
			balance, err = node.BalanceAtCanonicalHash(ctx, holder, common.HexToHash(block.Hash))
		} else {
			balance, err = node.ERC20BalanceAtCanonicalHash(
				ctx, holder, common.HexToAddress(*asset.Token), common.HexToHash(block.Hash))
		}
		if err == nil {
			err = record(ctx, db, networkID, asset, block.Position, block.Hash, balance, nil)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the EVM treasury's asset %s: %w", asset.ID, err))
		}
	}
	return errors.Join(failed...)
}
