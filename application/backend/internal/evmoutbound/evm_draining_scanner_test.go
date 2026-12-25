package evmoutbound_test

import (
	"bytes"
	"fmt"
	"math/big"
	"strings"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// erc20 transfer(address,uint256)
var drainTransferSelector = []byte{0xa9, 0x05, 0x9c, 0xbb}

func insertDrainBlock(tx *gorm.DB, world *drainWorld, blockchainID uuid.UUID, position int64) (models.ChainBlock, error) {
	header := world.Header(position)
	hash, parent := strings.ToLower(header.Hash().Hex()), strings.ToLower(header.ParentHash.Hex())
	blockTime := time.Unix(int64(header.Time), 0).UTC()
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, ParentHash: &parent, BlockTime: &blockTime,
		Status:   models.ChainBlockStatusCanonical,
		Metadata: datatypes.JSON([]byte(`{"stream":"live:evm:canonical:v1"}`)),
	}
	if err := tx.Omit(clause.Associations).Create(&block).Error; err != nil {
		return models.ChainBlock{}, fmt.Errorf("insert block %d: %w", position, err)
	}
	return block, nil
}

// Applies the send to the world's balances and describes it as the node's receipt would.
func (w *drainWorld) land(
	position int64, send *types.Transaction, index uint64, logIndex *uint64,
) (chainevm.Observation, error) {
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), send)
	if err != nil || send.To() == nil {
		return chainevm.Observation{}, fmt.Errorf("an unsendable transaction reached the block: %v", err)
	}
	from, to := drainAddress(sender.Hex()), drainAddress(send.To().Hex())
	fee := new(big.Int).Mul(new(big.Int).SetUint64(send.Gas()), send.GasFeeCap())
	if price := big.NewInt(drainGasPrice); send.GasFeeCap().Cmp(price) > 0 {
		fee = new(big.Int).Mul(new(big.Int).SetUint64(send.Gas()), price)
	}
	observation := chainevm.Observation{
		TxHash: strings.ToLower(send.Hash().Hex()), TransactionIndex: index,
		From: from, To: &to, ValueAtomic: send.Value().String(), FeeAtomic: fee.String(),
		Input: hexutil.Encode(send.Data()), Succeeded: true,
	}
	w.credit(position, from, false, new(big.Int).Neg(new(big.Int).Add(send.Value(), fee)))
	data := send.Data()
	if to == drainTokenContract && len(data) == 68 && bytes.Equal(data[:4], drainTransferSelector) {
		recipient := drainAddress(common.BytesToAddress(data[16:36]).Hex())
		amount := new(big.Int).SetBytes(data[36:68])
		w.credit(position, from, true, new(big.Int).Neg(amount))
		w.credit(position, recipient, true, amount)
		observation.Logs = []chainevm.LogObservation{{
			ContractAddress: drainTokenContract, LogIndex: *logIndex,
			Topics: []string{
				chainevm.ERC20TransferTopic, testutil.EVMAddressTopic(from), testutil.EVMAddressTopic(recipient),
			},
			Data: erc20SweepUint256(amount),
		}}
		*logIndex++
		return observation, nil
	}
	if len(data) > 0 {
		return chainevm.Observation{}, fmt.Errorf("the drain world only carries plain and token transfers")
	}
	w.credit(position, to, false, send.Value())
	return observation, nil
}
