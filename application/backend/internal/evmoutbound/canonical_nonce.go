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

// A node that does not hold a block may answer an account's nonce there as 0 (ethrex does), not with an error.
type BelowOwnNoncesError struct{ Answer, Own uint64 }

func (e *BelowOwnNoncesError) Error() string {
	if e.Own == 0 {
		return "the node answered nonce 0 at the block, where the gateway's next nonce is above 0 and none of its own " +
			"transactions has landed yet, so it cannot be told from a block the node does not hold"
	}
	return fmt.Sprintf("the node answered nonce %d at the block, below the %d the gateway's own transactions there "+
		"had already taken, so it does not hold that block", e.Answer, e.Own)
}

// Refuses an answer at a block below what the gateway's own transactions from address, landed in canonical blocks at or
// below its position, had taken: on a correct node the account's nonce there is at least that. A 0 counts only while the
// gateway's next nonce is 0 too.
func CheckOwnNonces(db *gorm.DB, blockchainID uuid.UUID, address string, position int64, answer uint64) error {
	var own, next string
	if err := db.Raw(`
		SELECT COALESCE(max(own.nonce) + 1, 0)::text, COALESCE(max(state.next_nonce), 0)::text
		  FROM evm_account_nonce_states AS state
		  LEFT JOIN LATERAL (
		       (SELECT allocation.nonce
		          FROM evm_nonce_allocations AS allocation
		         WHERE allocation.nonce_state_id = state.id
		           AND EXISTS (
		               SELECT 1
		                 FROM signed_transaction_intents AS intent
		                 JOIN chain_transactions AS landed
		                   ON landed.blockchain_id = allocation.blockchain_id AND landed.tx_hash = intent.tx_hash
		                 JOIN chain_blocks AS block
		                   ON block.id = landed.inclusion_block_id AND block.blockchain_id = landed.blockchain_id
		                  AND block.status = 'canonical' AND block.position <= ?
		                -- Through withdrawal_id, which is indexed; evm_nonce_allocation_id is not.
		                WHERE intent.withdrawal_id = allocation.withdrawal_id
		                  AND intent.evm_nonce_allocation_id = allocation.id)
		         ORDER BY allocation.nonce DESC
		         LIMIT 1)
		       UNION ALL
		       (SELECT allocation.nonce
		          FROM evm_sweep_nonce_allocations AS allocation
		          JOIN evm_sweep_signed_transaction_intents AS intent
		            ON intent.evm_sweep_nonce_allocation_id = allocation.id
		          JOIN chain_transactions AS landed
		            ON landed.blockchain_id = allocation.blockchain_id AND landed.tx_hash = intent.tx_hash
		          JOIN chain_blocks AS block
		            ON block.id = landed.inclusion_block_id AND block.blockchain_id = landed.blockchain_id
		           AND block.status = 'canonical' AND block.position <= ?
		         WHERE allocation.nonce_state_id = state.id
		         ORDER BY allocation.nonce DESC
		         LIMIT 1)) AS own ON TRUE
		 WHERE state.blockchain_id = ? AND state.address = ?`,
		position, position, blockchainID, strings.ToLower(address)).Row().Scan(&own, &next); err != nil {
		return fmt.Errorf("read the gateway's own EVM nonces: %w", err)
	}
	taken, err := strconv.ParseUint(own, 10, 64)
	cursor, cursorErr := strconv.ParseUint(next, 10, 64)
	if err != nil || cursorErr != nil {
		return errors.New("invalid count of the gateway's own EVM nonces")
	}
	if answer < taken || answer == 0 && cursor > 0 {
		return &BelowOwnNoncesError{Answer: answer, Own: taken}
	}
	return nil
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
