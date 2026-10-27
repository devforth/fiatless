package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Proves a wallet from its own state on the network's node at the scanner's latest block; no index is asked.
const TerminalVerifierNodeState = "node_state"

const (
	nodeStateUnavailableCode = "history_evm_node_state_unavailable"
	nodeStateUnservableCode  = "history_evm_node_state_unservable"
	// A nonce or code never returns to zero, so no later walk can make that address fresh.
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

// Under node_state nothing asks an indexer; a call that reaches one anyway is refused, not sent.
type NoIndexer struct{}

var errNoIndexer = errors.New("node_state composes no indexer")

func (NoIndexer) ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	return nil, errNoIndexer
}

func (NoIndexer) ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error) {
	return nil, errNoIndexer
}

type nodeStateVerifier struct {
	db   *gorm.DB
	node NodeStateReader
}

func NewNodeStateVerifier(db *gorm.DB, node NodeStateReader) (TerminalVerifier, error) {
	if db == nil || interfaceNil(node) {
		return nil, errors.New("the node_state verifier requires the database and the network's node")
	}
	return &nodeStateVerifier{db: db, node: node}, nil
}

func (v *nodeStateVerifier) Name() string { return TerminalVerifierNodeState }

type stateAsset struct {
	id       uuid.UUID
	decimals uint8
	contract string // empty for the native asset
}

type scannerTip struct {
	position int64
	hash     common.Hash
}

// Read at the scanner's latest block C, not the boundary B, whose state a node may have pruned.
func (v *nodeStateVerifier) VerifyTerminal(
	ctx context.Context, request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	if request.Address == "" || request.FloorPosition == nil || request.WalletID == uuid.Nil {
		// The provisioning preflight names no wallet, and nothing network-wide is ever certified.
		return TerminalEvidence{}, fmt.Errorf("%w: %s proves one wallet's own state and was asked about none",
			ErrTerminalCoverageUnprovable, TerminalVerifierNodeState)
	}
	wallet, err := fixedHex("history wallet", request.Address, 20)
	if err != nil {
		return TerminalEvidence{}, historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}
	assets, err := stateAssets(request.Stream, request.Assets)
	if err != nil {
		return TerminalEvidence{}, historybackfill.PermanentFailure("history_evm_asset_snapshot_invalid", err)
	}
	account := common.HexToAddress(wallet)

	header, err := v.node.HeaderByNumber(ctx, big.NewInt(request.FrozenPosition))
	if err != nil {
		return TerminalEvidence{}, nodeStateUnavailable(err)
	}
	if header == nil {
		return TerminalEvidence{}, nodeStateUnavailable(fmt.Errorf("the node has no block %d", request.FrozenPosition))
	}
	if header.Hash() != common.HexToHash(request.FrozenBlockHash) {
		return TerminalEvidence{}, nodeStateRefused("history_evm_node_state_boundary_reorged", fmt.Errorf(
			"block %d is %s on the node, not the frozen %s",
			request.FrozenPosition, header.Hash().Hex(), request.FrozenBlockHash))
	}
	tip, credited, err := v.credited(ctx, request, wallet, assets)
	if err != nil {
		return TerminalEvidence{}, err
	}
	// A rewind can leave the scanner below the boundary; what it has not read, the ledger does not hold.
	if tip.position < request.FrozenPosition {
		return TerminalEvidence{}, nodeStateUnavailable(fmt.Errorf(
			"the scanner is at block %d, below the boundary %d", tip.position, request.FrozenPosition))
	}
	var nonce hexutil.Uint64
	if err := v.node.CallContext(ctx, &nonce, "eth_getTransactionCount", account,
		gethrpc.BlockNumberOrHashWithHash(tip.hash, true)); err != nil {
		return TerminalEvidence{}, nodeStateUnavailable(err)
	}
	// Nonces only grow: zero at C means the address never sent, before B or since.
	if nonce != 0 {
		return TerminalEvidence{}, nodeStateRefused(NodeStateNonceNonzeroCode,
			fmt.Errorf("%s has nonce %d at block %d", wallet, nonce, tip.position))
	}
	code, err := v.node.CodeAtCanonicalHash(ctx, account, tip.hash)
	if err != nil {
		return TerminalEvidence{}, nodeStateUnavailable(err)
	}
	if len(code) != 0 {
		return TerminalEvidence{}, nodeStateRefused(NodeStateCodePresentCode,
			fmt.Errorf("%s has %d bytes of code at block %d", wallet, len(code), tip.position))
	}
	for _, asset := range assets {
		var balance *big.Int
		if asset.contract == "" {
			balance, err = v.node.BalanceAtCanonicalHash(ctx, account, tip.hash)
		} else {
			balance, err = v.node.ERC20BalanceAtCanonicalHash(ctx, account, common.HexToAddress(asset.contract), tip.hash)
		}
		if err != nil {
			return TerminalEvidence{}, nodeStateUnavailable(err)
		}
		held, err := atomicSum(credited[asset.id], asset.decimals)
		if err != nil || balance == nil || balance.Cmp(held) != 0 {
			return TerminalEvidence{}, nodeStateRefused("history_evm_node_state_balance_mismatch", fmt.Errorf(
				"asset %s: the node holds %v at block %d, the wallet is credited %q",
				asset.id, balance, tip.position, credited[asset.id]))
		}
	}
	return TerminalEvidence{
		Verifier: TerminalVerifierNodeState, Provider: request.Provider, ChainID: request.ChainID,
		IndexedThrough: tip.position, BoundaryHash: request.FrozenBlockHash,
	}, nil
}

// Two pages: the first links what the scanner recorded before activation, so the proof counts it as credited.
func (a *Adapter) nodeStatePage(
	ctx context.Context,
	verifier *nodeStateVerifier,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) (historybackfill.Page, error) {
	var transactions []canonical.Transaction
	var read []canonical.BlockReference
	done := state.Relinked
	if !state.Relinked {
		hashes, err := verifier.unlinked(ctx, job, boundary.Position, snapshot)
		if err != nil {
			return historybackfill.Page{}, err
		}
		transactions, read, err = a.importCandidates(ctx, job, boundary, snapshot, hashes, job.Stream)
		if err != nil {
			return historybackfill.Page{}, historybackfill.Classify(ctx, "history_evm", err, sentinels...)
		}
		transactions, err = normalizeTransactions(transactions)
		if err != nil {
			return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_conflicting_observation", err)
		}
		state.Relinked = true
		done = len(hashes) == 0
	}
	if done {
		if err := a.verifyTerminal(ctx, job, boundary, snapshot); err != nil {
			return historybackfill.Page{}, err
		}
		state.Complete = true
	}
	encoded, err := marshalCursor(state, job.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_cursor_encoding_failed", err)
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.observedAt())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_batch_invalid", err)
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: done, Read: read}, nil
}

// An empty set would certify "every asset" vacuously.
func stateAssets(stream string, snapshot AssetSnapshot) ([]stateAsset, error) {
	switch stream {
	case StreamTxList:
		if snapshot.Native == nil || snapshot.Native.ChainAssetID == uuid.Nil {
			return nil, errors.New("native history carries no native asset")
		}
		native := snapshot.Native
		return []stateAsset{{id: native.ChainAssetID, decimals: native.Decimals}}, nil
	case StreamTokenTx:
		assets := make([]stateAsset, 0, len(snapshot.Tokens))
		for _, contract := range sortedContracts(snapshot.Tokens) {
			token := snapshot.Tokens[contract]
			assets = append(assets, stateAsset{id: token.ChainAssetID, decimals: token.Decimals, contract: contract})
		}
		if len(assets) == 0 {
			return nil, errors.New("token history carries no token")
		}
		return assets, nil
	default:
		return nil, fmt.Errorf("unsupported history stream %q", stream)
	}
}

func assetIDs(assets []stateAsset) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(assets))
	for _, asset := range assets {
		ids = append(ids, asset.id)
	}
	return ids
}

// Only what is credited to this wallet counts. One statement, so the tip and the sums are one snapshot.
func (v *nodeStateVerifier) credited(
	ctx context.Context, request TerminalVerificationRequest, wallet string, assets []stateAsset,
) (scannerTip, map[uuid.UUID]string, error) {
	var rows []struct {
		Position     int64      `gorm:"column:position"`
		Hash         string     `gorm:"column:hash"`
		ChainAssetID *uuid.UUID `gorm:"column:chain_asset_id"`
		Amount       *string    `gorm:"column:amount"`
	}
	if err := v.db.WithContext(ctx).Raw(`
		WITH tip AS (
			SELECT next_position - 1 AS position, last_block_hash AS hash
			  FROM chain_sync_checkpoints
			 WHERE blockchain_id = ? AND stream = ? AND last_block_hash IS NOT NULL
		)
		SELECT tip.position, tip.hash, credited.chain_asset_id, credited.amount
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
	`, request.BlockchainID, chainevm.Stream, request.BlockchainID, wallet, request.WalletID,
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
	return scannerTip{position: rows[0].Position, hash: common.HexToHash(hash)}, credited, nil
}

// Recorded before activation, so the scanner linked no wallet; only unlinked canonical records come back.
func (v *nodeStateVerifier) unlinked(
	ctx context.Context, job historybackfill.Job, boundary int64, snapshot AssetSnapshot,
) ([]string, error) {
	wallet, err := fixedHex("history wallet", job.Address, 20)
	if err != nil {
		return nil, historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}
	assets, err := stateAssets(job.Stream, snapshot)
	if err != nil {
		return nil, historybackfill.PermanentFailure("history_evm_asset_snapshot_invalid", err)
	}
	var unlinked []string
	if err := v.db.WithContext(ctx).Raw(`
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
