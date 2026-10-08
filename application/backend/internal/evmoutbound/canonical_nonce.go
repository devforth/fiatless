package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrCanonicalNonceUnreadable = errors.New("EVM nonce at the canonical block is unreadable")

type RawRPC interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// Raw EIP-1898 selector with requireCanonical: a block off the node's chain is an error, never an answer.
func NonceAtCanonicalBlock(
	ctx context.Context,
	node RawRPC,
	account common.Address,
	blockHash common.Hash,
) (uint64, error) {
	if node == nil || blockHash == (common.Hash{}) {
		return 0, ErrCanonicalNonceUnreadable
	}
	var nonce *hexutil.Uint64
	if err := node.CallContext(ctx, &nonce, "eth_getTransactionCount",
		account, gethrpc.BlockNumberOrHashWithHash(blockHash, true)); err != nil {
		return 0, err
	}
	if nonce == nil {
		return 0, ErrCanonicalNonceUnreadable
	}
	return uint64(*nonce), nil
}

// A nonce and the confirmed block to read the account at; with ReorgDepth set, the answer counts once that block is
// below it.
type ConsumedNonceCheck struct {
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	Address       string    `gorm:"column:source_address"`
	Nonce         string    `gorm:"column:nonce"`
	BlockID       uuid.UUID `gorm:"column:block_id"`
	BlockPosition int64     `gorm:"column:block_position"`
	BlockHash     string    `gorm:"column:block_hash"`
	// The deepest reorg the recording scanner follows; the schema admits the proof only below it.
	ReorgDepth uint64 `gorm:"column:reorg_depth"`
}

// Reads the account nonce at the confirmed block; true when it proves the nonce taken there.
func (check ConsumedNonceCheck) Consumed(ctx context.Context, node RawRPC) (uint64, bool, error) {
	nonce, err := strconv.ParseUint(check.Nonce, 10, 64)
	if err != nil || !common.IsHexAddress(check.Address) || !common.IsHexHash(check.BlockHash) {
		return 0, false, errors.New("invalid consumed-nonce check")
	}
	account, err := NonceAtCanonicalBlock(ctx, node, common.HexToAddress(check.Address), common.HexToHash(check.BlockHash))
	if err != nil {
		return 0, false, err
	}
	return account, account > nonce, nil
}

// Records the node's answer; the schema admits it only at a canonical, confirmed block. Idempotent per block.
func RecordNonceConsumption(tx *gorm.DB, check ConsumedNonceCheck, accountNonce uint64, provider, observer string) error {
	if err := tx.Exec(`
		INSERT INTO evm_nonce_consumption_proofs (
			blockchain_id, address, nonce, block_id, block_position, block_hash,
			account_nonce, provider, observed_by, followed_reorg_depth)
		VALUES (?, ?, ?::numeric, ?, ?, ?, ?::numeric, ?, ?, ?)
		ON CONFLICT (blockchain_id, address, nonce, block_id) DO NOTHING
	`, check.BlockchainID, strings.ToLower(check.Address), check.Nonce, check.BlockID, check.BlockPosition,
		check.BlockHash, strconv.FormatUint(accountNonce, 10), provider, observer,
		int64(check.ReorgDepth)).Error; err != nil {
		return fmt.Errorf("record the EVM nonce consumption proof: %w", err)
	}
	return nil
}
