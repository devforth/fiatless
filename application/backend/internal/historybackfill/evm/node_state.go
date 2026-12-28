package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

const (
	nodeStateUnavailableCode = "history_evm_node_state_unavailable"
	nodeStateUnservableCode  = "history_evm_node_state_unservable"
	// Someone else's transaction or code never goes away, so no later walk can make that address fresh.
	NodeStateNonceNonzeroCode = "history_evm_node_state_nonce_nonzero"
	NodeStateCodePresentCode  = "history_evm_node_state_code_present"
)

// Every state read is bound to one block's hash with requireCanonical (EIP-1898).
type NodeStateReader interface {
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	CallContext(ctx context.Context, result any, method string, args ...any) error
	BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error)
	ERC20BalanceAtCanonicalHash(context.Context, common.Address, common.Address, common.Hash) (*big.Int, error)
	CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error)
}

type stateAsset struct {
	id       uuid.UUID
	decimals uint8
	contract string // empty for the native asset
}

type scannerTip struct {
	position int64
	hash     common.Hash
	// The install's own transactions from the wallet that landed at or below the tip: a payment sent back.
	sent uint64
}

// Only an address this deployment allocated has a floor: nothing on chain predates it.
func (a *Adapter) verify(
	ctx context.Context, job historybackfill.Job, boundary historybackfill.FrozenBoundary, assets []stateAsset,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.HistoryFloorPosition == nil {
		return historybackfill.PermanentFailure("history_evm_untrusted_floor", fmt.Errorf(
			"deposit wallet %s has no recorded history floor: only an address this deployment allocated is "+
				"certified, since a wallet marked 'completed' is never re-run and becomes sweepable",
			job.DepositWalletID))
	}
	err := a.prove(ctx, job, boundary, assets)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var named *historybackfill.SafeError
	// The last attempt names the node rather than a spent budget.
	if errors.As(err, &named) && named.Code == nodeStateUnavailableCode && job.AttemptCount+1 >= job.MaxAttempts {
		return &historybackfill.SafeError{Code: nodeStateUnservableCode, PublicMessage: named.PublicMessage, Cause: err}
	}
	return historybackfill.Classify(ctx, "history_evm", err, sentinels...)
}

// Read at the scanner's latest block C, not the boundary B, whose state a node may have pruned.
func (a *Adapter) prove(
	ctx context.Context, job historybackfill.Job, boundary historybackfill.FrozenBoundary, assets []stateAsset,
) error {
	wallet, err := fixedHex("history wallet", job.Address, 20)
	if err == nil && job.WalletID == uuid.Nil {
		err = errors.New("history job names no wallet")
	}
	if err != nil {
		return historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}
	account := common.HexToAddress(wallet)

	header, err := a.state.HeaderByNumber(ctx, big.NewInt(boundary.Position))
	if err != nil {
		return nodeStateUnavailable(err)
	}
	if header == nil {
		return nodeStateUnavailable(fmt.Errorf("the node has no block %d", boundary.Position))
	}
	if header.Hash() != common.HexToHash(boundary.BlockHash) {
		return nodeStateRefused("history_evm_node_state_boundary_reorged", fmt.Errorf(
			"block %d is %s on the node, not the frozen %s", boundary.Position, header.Hash().Hex(), boundary.BlockHash))
	}
	tip, credited, err := a.credited(ctx, job, wallet, assets)
	if err != nil {
		return err
	}
	// A rewind can leave the scanner below the boundary; what it has not read, the ledger does not hold.
	if tip.position < boundary.Position {
		return nodeStateUnavailable(fmt.Errorf(
			"the scanner is at block %d, below the boundary %d", tip.position, boundary.Position))
	}
	var nonce hexutil.Uint64
	if err := a.state.CallContext(ctx, &nonce, "eth_getTransactionCount", account,
		gethrpc.BlockNumberOrHashWithHash(tip.hash, true)); err != nil {
		return nodeStateUnavailable(err)
	}
	// Nonces only grow: one above our own sends at C means someone else sent from the address, before B or since.
	if uint64(nonce) > tip.sent {
		return nodeStateRefused(NodeStateNonceNonzeroCode,
			fmt.Errorf("%s has nonce %d at block %d, %d of them ours", wallet, nonce, tip.position, tip.sent))
	}
	code, err := a.state.CodeAtCanonicalHash(ctx, account, tip.hash)
	if err != nil {
		return nodeStateUnavailable(err)
	}
	if len(code) != 0 {
		return nodeStateRefused(NodeStateCodePresentCode,
			fmt.Errorf("%s has %d bytes of code at block %d", wallet, len(code), tip.position))
	}
	for _, asset := range assets {
		var balance *big.Int
		if asset.contract == "" {
			balance, err = a.state.BalanceAtCanonicalHash(ctx, account, tip.hash)
		} else {
			balance, err = a.state.ERC20BalanceAtCanonicalHash(ctx, account, common.HexToAddress(asset.contract), tip.hash)
		}
		if err != nil {
			return nodeStateUnavailable(err)
		}
		held, err := atomicSum(credited[asset.id], asset.decimals)
		// The balance check opens a gap for these coins, and it reads only addresses whose history is complete.
		if err == nil && balance != nil && asset.contract == "" && balance.Cmp(held) > 0 {
			untraced, err := a.passedUntraced(ctx, job, tip.position)
			if err != nil {
				return err
			}
			if untraced {
				continue
			}
		}
		if err != nil || balance == nil || balance.Cmp(held) != 0 {
			return nodeStateRefused("history_evm_node_state_balance_mismatch", fmt.Errorf(
				"asset %s: the node holds %v at block %d, the wallet is credited %q",
				asset.id, balance, tip.position, credited[asset.id]))
		}
	}
	return nil
}

func assetIDs(assets []stateAsset) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(assets))
	for _, asset := range assets {
		ids = append(ids, asset.id)
	}
	return ids
}

// Only what is credited to this wallet counts. One statement, so the tip, our sends and the sums are one snapshot.
func (a *Adapter) credited(
	ctx context.Context, job historybackfill.Job, wallet string, assets []stateAsset,
) (scannerTip, map[uuid.UUID]string, error) {
	var rows []struct {
		Position     int64      `gorm:"column:position"`
		Hash         string     `gorm:"column:hash"`
		Sent         uint64     `gorm:"column:sent"`
		ChainAssetID *uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       *string    `gorm:"column:amount"`
	}
	if err := a.db.WithContext(ctx).Raw(`
		WITH tip AS (
			SELECT next_position - 1 AS position, last_block_hash AS hash
			  FROM chain_sync_checkpoints
			 WHERE blockchain_id = ? AND stream = ? AND last_block_hash IS NOT NULL
		)
		SELECT tip.position, tip.hash, credited.chain_asset_id, credited.amount,
		       (SELECT count(*)
		          FROM evm_account_nonce_states AS state
		          JOIN evm_nonce_allocations AS allocation ON allocation.nonce_state_id = state.id
		         WHERE state.blockchain_id = ? AND state.address = ?
		           AND `+sqlfrag.OwnNonceLanded("tip.position")+`) AS sent
		  FROM tip
		  LEFT JOIN LATERAL (
			SELECT effect.chain_asset_id, SUM(effect.amount)::text AS amount
			  FROM chain_effects AS effect
			  JOIN chain_events AS event
			    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
			 WHERE effect.blockchain_id = ? AND effect.address = ? AND effect.wallet_id = ?
			   AND effect.chain_asset_id IN ?
			   AND effect.kind IN ('balance_delta', 'fee')
			   AND event.status = 'canonical' AND event.block_position <= tip.position
			 GROUP BY effect.chain_asset_id
		  ) AS credited ON true
	`, job.BlockchainID, chainevm.Stream, job.BlockchainID, wallet, job.BlockchainID, wallet, job.WalletID,
		assetIDs(assets)).Scan(&rows).Error; err != nil {
		return scannerTip{}, nil, fmt.Errorf("read the scanner's tip and the wallet's credited effects: %w", err)
	}
	if len(rows) == 0 {
		return scannerTip{}, nil, errors.New("the network has no live scanner checkpoint")
	}
	hash, err := fixedHex("scanner tip hash", rows[0].Hash, 32)
	if err != nil {
		return scannerTip{}, nil, err
	}
	credited := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		if row.ChainAssetID != nil && row.Amount != nil {
			credited[*row.ChainAssetID] = *row.Amount
		}
	}
	return scannerTip{position: rows[0].Position, hash: common.HexToHash(hash), sent: rows[0].Sent}, credited, nil
}

// Whether the scanner read a block above the wallet's floor without the internal transfers of some transaction.
func (a *Adapter) passedUntraced(ctx context.Context, job historybackfill.Job, tip int64) (bool, error) {
	var passed bool
	if err := a.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM chain_sync_checkpoints AS checkpoint
			  JOIN audit_events AS event
			    ON event.target_type = 'chain_sync_checkpoint' AND event.target_id = checkpoint.id::text
			 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?
			   AND event.action = 'chain_sync_checkpoint.pass_untraceable'
			   AND event.metadata->'position' BETWEEN to_jsonb(?::bigint) AND to_jsonb(?::bigint))
	`, job.BlockchainID, chainevm.Stream, *job.HistoryFloorPosition+1, tip).Scan(&passed).Error; err != nil {
		return false, fmt.Errorf("read the blocks passed without their internal transfers: %w", err)
	}
	return passed, nil
}

// Recorded before activation, so the scanner linked no wallet; only unlinked canonical records come back.
func (a *Adapter) unlinked(
	ctx context.Context, job historybackfill.Job, boundary int64, assets []stateAsset,
) ([]string, error) {
	wallet, err := fixedHex("history wallet", job.Address, 20)
	if err != nil {
		return nil, historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}
	var unlinked []string
	if err := a.db.WithContext(ctx).Raw(`
		SELECT DISTINCT chain_tx.tx_hash
		  FROM chain_effects AS effect
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS chain_tx
		    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
		 WHERE effect.blockchain_id = ? AND effect.address = ? AND effect.chain_asset_id IN ?
		   AND effect.wallet_id IS NULL
		   AND event.status = 'canonical' AND event.block_position <= ?
		 ORDER BY chain_tx.tx_hash
	`, job.BlockchainID, wallet, assetIDs(assets), boundary).Scan(&unlinked).Error; err != nil {
		return nil, fmt.Errorf("list the wallet's unlinked transactions: %w", err)
	}
	hashes := make([]string, 0, len(unlinked))
	for _, hash := range unlinked {
		canonicalHash, err := fixedHex("recorded transaction hash", hash, 32)
		if err != nil {
			return nil, historybackfill.PermanentFailure("history_evm_malformed_observation", err)
		}
		hashes = append(hashes, canonicalHash)
	}
	return hashes, nil
}

func atomicSum(recorded string, decimals uint8) (*big.Int, error) {
	if recorded == "" {
		return new(big.Int), nil
	}
	amount, err := ledger.ParseExactAmount(recorded)
	if err != nil {
		return nil, err
	}
	return amount.AtomicUnits(uint32(decimals))
}

func nodeStateUnavailable(cause error) error {
	return &historybackfill.SafeError{
		Code:          nodeStateUnavailableCode,
		PublicMessage: "The network's node could not serve this address's recent state.",
		Retryable:     true,
		Cause:         cause,
	}
}

func nodeStateRefused(code string, cause error) error {
	return &historybackfill.SafeError{
		Code:          code,
		PublicMessage: "This address's state on the network does not match what the ledger credits it.",
		Retryable:     false,
		Cause:         cause,
	}
}
