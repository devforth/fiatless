package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// What the door reads from a node.
type reanchorNode interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	BalanceAtCanonicalHash(ctx context.Context, account common.Address, blockHash common.Hash) (*big.Int, error)
	NonceAtCanonicalHash(ctx context.Context, account common.Address, blockHash common.Hash) (uint64, error)
	ERC20BalanceAtCanonicalHash(
		ctx context.Context, account common.Address, contract common.Address, blockHash common.Hash) (*big.Int, error)
	FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error)
}

// Opens the network's configured node and the archive endpoint, each proven to serve that network.
type ReanchorNodeOpener func(ctx context.Context, blockchainID uuid.UUID, archiveURL string) (
	configured, archive *eth_client.EthereumClient, err error)

// The reasons a live EVM scanner records for a block its node no longer keeps.
var retentionReasons = []string{chainevm.NodeStateUnavailable, chainevm.NodeHistoryUnavailable,
	chainevm.NodeResponseTooLarge}

const (
	DefaultReanchorLogSpan = 1000
	// geth refuses more than 1000 addresses in one topic position.
	reanchorTopicBatch = 500
)

// Between tries of one failed node read, and the most one try may take; a test shortens both.
var (
	reanchorRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	reanchorCallTimeout = time.Minute
)

var (
	ErrNotWedged             = errors.New("the scanner is not waiting on a block its node no longer keeps")
	ErrAnchorNotAhead        = errors.New("the anchor is not above the last block the scanner holds")
	ErrAnchorNotFinalized    = errors.New("the anchor is not a finalized block on the configured node")
	ErrArchiveDisagrees      = errors.New("the archive endpoint does not answer for the chain the scanner holds")
	ErrGapNotEmpty           = errors.New("money of this deployment moved in the gap")
	ErrLogControlFailed      = errors.New("the archive endpoint did not return a transfer this deployment recorded")
	ErrReanchorStateMoved    = errors.New("the scanner's checkpoint changed while the proof ran")
	ErrTrackedAddressesMoved = errors.New("the tracked addresses or listed tokens changed while the proof ran")
)

var erc20Transfer = common.HexToHash(chainevm.ERC20TransferTopic)

type ReanchorRequest struct {
	BlockchainID uuid.UUID
	Anchor       uint64
	ArchiveURL   string
	// Blocks per eth_getLogs call: the archive provider's range limit.
	LogSpan  uint64
	Operator string
	Reason   string
	// Progress lines while the proof reads the archive; nil discards them.
	Progress io.Writer
}

type ReanchorResult struct {
	CheckpointID    uuid.UUID
	BlockchainID    uuid.UUID
	WaitedOn        string
	LastSuccess     *time.Time
	LastScanned     int64
	LastScannedHash string
	Anchor          int64
	AnchorHash      string
	AnchorParent    string
	AnchorTime      time.Time
	Finalized       uint64
	Observed        uint64
	ArchiveHost     string
	Addresses       int
	AddressDigest   string
	Tokens          []string
	StateReads      int
	LogCalls        int
	LogSpan         uint64
	LogControl      string
	AnchorBlockID   uuid.UUID
	VersionBefore   int64
	AuditEventID    uuid.UUID

	finalizedHash, observedHash string
}

type reanchorCheckpoint struct {
	ID            uuid.UUID  `gorm:"column:id"`
	NextPosition  int64      `gorm:"column:next_position"`
	LastBlockID   *uuid.UUID `gorm:"column:last_block_id"`
	LastBlockHash *string    `gorm:"column:last_block_hash"`
	Version       int64      `gorm:"column:version"`
	HaltedAt      *time.Time `gorm:"column:halted_at"`
	HaltReason    *string    `gorm:"column:halt_reason"`
	LastError     *string    `gorm:"column:last_error"`
	LastSuccess   *time.Time `gorm:"column:last_successful_scan_at"`
	TraceMethod   string     `gorm:"column:trace_method"`
}

type reanchorToken struct {
	ID       uuid.UUID `gorm:"column:id"`
	Contract string    `gorm:"column:contract"`
}

// Moves a live EVM scanner wedged past its node's retention to a finalized anchor, only once the archive proves
// that nothing of this deployment moved in the blocks it skips. One transaction writes the anchor, the checkpoint
// and the audit row; a refusal writes nothing.
func Reanchor(ctx context.Context, db *gorm.DB, open ReanchorNodeOpener, request ReanchorRequest) (ReanchorResult, error) {
	result := ReanchorResult{BlockchainID: request.BlockchainID}
	if db == nil || request.BlockchainID == uuid.Nil {
		return result, errors.New("re-anchor requires a database and a network")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("re-anchor requires an operator and a reason")
	}
	if open == nil {
		return result, errors.New("this process opens no node to check the anchor on: run the fiatless binary")
	}
	if request.Anchor > math.MaxInt64 {
		return result, fmt.Errorf("%w: block %d is past any position the scanner stores", ErrAnchorNotAhead, request.Anchor)
	}
	span := request.LogSpan
	if span == 0 {
		span = DefaultReanchorLogSpan
	}
	result.LogSpan = span
	progress := request.Progress
	if progress == nil {
		progress = io.Discard
	}
	archiveHost, err := endpointHost(request.ArchiveURL)
	if err != nil {
		return result, err
	}
	result.ArchiveHost = archiveHost

	checkpoint, err := wedgedCheckpoint(ctx, db, request.BlockchainID, retentionReasons)
	if err != nil {
		return result, err
	}
	start := checkpoint.NextPosition
	anchor := int64(request.Anchor)
	result.CheckpointID, result.WaitedOn, result.LastSuccess = checkpoint.ID, *checkpoint.LastError, checkpoint.LastSuccess
	result.LastScanned, result.LastScannedHash, result.VersionBefore = start-1, *checkpoint.LastBlockHash, checkpoint.Version
	if anchor < start {
		return result, fmt.Errorf("%w: the scanner holds block %d and waits on %d; choose a finalized block at or "+
			"above %d; nothing was written", ErrAnchorNotAhead, start-1, start, start)
	}

	configured, archive, err := open(ctx, request.BlockchainID, request.ArchiveURL)
	if err != nil {
		return result, fmt.Errorf("open the nodes: %w; nothing was written", err)
	}
	defer configured.Close()
	defer archive.Close()

	anchorHeader, err := checkAnchor(ctx, configured, archive, request.Anchor, &result)
	if err != nil {
		return result, err
	}
	tip, err := header(ctx, archive, uint64(start-1)) //nolint:gosec // G115: wedgedCheckpoint held start above 0
	if err != nil {
		return result, fmt.Errorf("read block %d, the last the scanner holds, on the archive endpoint: %s; "+
			"nothing was written", start-1, nodeAnswer(err))
	}
	if !strings.EqualFold(tip.Hash().Hex(), result.LastScannedHash) {
		return result, fmt.Errorf("%w: it has block %d as %s, the scanner holds %s; check that -archive serves "+
			"this network's chain, and that the scanner's last block is still canonical; nothing was written",
			ErrArchiveDisagrees, start-1, tip.Hash().Hex(), result.LastScannedHash)
	}

	addresses, tokens, err := reanchorSubjects(db.WithContext(ctx), request.BlockchainID)
	if err != nil {
		return result, err
	}
	result.Addresses, result.AddressDigest = len(addresses), addressDigest(addresses)
	for _, token := range tokens {
		result.Tokens = append(result.Tokens, token.Contract)
	}
	fmt.Fprintf(progress, "gap [%d, %d], %d blocks; proving it holds nothing for %d tracked address(es) and %d "+
		"token(s) on %s\n", start, anchor, anchor-start+1, len(addresses), len(tokens), archiveHost)

	moved, reads, err := compareEnds(ctx, archive, addresses, tokens, tip.Hash(), anchorHeader.Hash(),
		start-1, anchor)
	result.StateReads = reads
	if err != nil {
		return result, err
	}
	fmt.Fprintf(progress, "state at blocks %d and %d: %d read(s), %d difference(s)\n", start-1, anchor, reads, len(moved))
	if len(moved) > 0 {
		return result, fmt.Errorf("%w: %s; the scanner must read these blocks: point the network at a node that "+
			"serves them and let it catch up; nothing was written", ErrGapNotEmpty, strings.Join(moved, "; "))
	}

	result.LogControl = "not needed: no token is listed or no address is tracked"
	if len(tokens) > 0 && len(addresses) > 0 {
		control, err := logControl(ctx, db.WithContext(ctx), archive, request.BlockchainID, start)
		if err != nil {
			return result, err
		}
		result.LogControl = control
		hits, calls, err := gapTransfers(ctx, archive, progress, addresses, tokens, start, anchor, span)
		result.LogCalls = calls
		if err != nil {
			return result, err
		}
		if len(hits) > 0 {
			return result, fmt.Errorf("%w: %d token transfer(s) touch a tracked address: %s; the scanner must read "+
				"these blocks: point the network at a node that serves them and let it catch up; nothing was written",
				ErrGapNotEmpty, len(hits), strings.Join(hits, "; "))
		}
		fmt.Fprintf(progress, "token transfers over the gap: %d eth_getLogs call(s), none touches a tracked address\n",
			calls)
	}

	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return writeReanchor(tx, request, checkpoint, anchorHeader, addresses, tokens, &result)
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

func wedgedCheckpoint(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, reasons []string) (reanchorCheckpoint, error) {
	var checkpoint reanchorCheckpoint
	found := db.WithContext(ctx).Raw(`
		SELECT checkpoint.id, checkpoint.next_position, checkpoint.last_block_id, checkpoint.last_block_hash,
		       checkpoint.version, checkpoint.halted_at, checkpoint.halt_reason, checkpoint.last_error,
		       checkpoint.last_successful_scan_at, COALESCE(block.metadata->>?, '') AS trace_method
		  FROM chain_sync_checkpoints AS checkpoint
		  LEFT JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?
	`, chainevm.TraceMethodKey, blockchainID, chainevm.Stream).Scan(&checkpoint)
	if found.Error != nil {
		return checkpoint, fmt.Errorf("load the scanner checkpoint: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return checkpoint, fmt.Errorf("%w: network %s has no %s checkpoint; the door acts on an EVM network's "+
			"live scanner; nothing was written", ErrNotWedged, blockchainID, chainevm.Stream)
	}
	if checkpoint.HaltedAt != nil {
		return checkpoint, fmt.Errorf("%w: checkpoint %s is halted (%s); follow https://devforth.github.io/fiatless/operate/incidents/halted-scanner and "+
			"Clear halt on the network's console page instead; nothing was written", ErrNotWedged, checkpoint.ID,
			derefString(checkpoint.HaltReason))
	}
	if checkpoint.LastError == nil || !slices.Contains(reasons, *checkpoint.LastError) {
		return checkpoint, fmt.Errorf("%w: checkpoint %s last recorded %q, not %s; a scanner that is only behind, "+
			"or fails on anything else, keeps every block it has not read: fix its node instead; nothing was written",
			ErrNotWedged, checkpoint.ID, derefString(checkpoint.LastError), strings.Join(reasons, " or "))
	}
	if checkpoint.LastBlockID == nil || checkpoint.LastBlockHash == nil || checkpoint.NextPosition < 1 {
		return checkpoint, fmt.Errorf("%w: checkpoint %s holds no block; nothing was written", ErrNotWedged,
			checkpoint.ID)
	}
	return checkpoint, nil
}

// The anchor as the configured node finalized it, with the same identity on the archive endpoint.
func checkAnchor(
	ctx context.Context, configured, archive reanchorNode, anchor uint64, result *ReanchorResult,
) (*types.Header, error) {
	finalized, err := tagHeader(ctx, configured, gethrpc.FinalizedBlockNumber)
	if err != nil {
		return nil, fmt.Errorf("%w: the configured node gave no finalized block (%s); nothing was written",
			ErrAnchorNotFinalized, nodeAnswer(err))
	}
	observed, err := tagHeader(ctx, configured, gethrpc.LatestBlockNumber)
	if err != nil {
		return nil, fmt.Errorf("read the configured node's head: %s; nothing was written", nodeAnswer(err))
	}
	result.Finalized, result.Observed = finalized.Number.Uint64(), observed.Number.Uint64()
	result.finalizedHash, result.observedHash = finalized.Hash().Hex(), observed.Hash().Hex()
	if anchor > result.Finalized || result.Finalized > result.Observed || result.Observed > math.MaxInt64 {
		return nil, fmt.Errorf("%w: the configured node finalized block %d (head %d); choose an anchor at or "+
			"below it; nothing was written", ErrAnchorNotFinalized, result.Finalized, result.Observed)
	}
	onConfigured, err := header(ctx, configured, anchor)
	if err != nil {
		return nil, fmt.Errorf("read the anchor %d on the configured node: %s; nothing was written",
			anchor, nodeAnswer(err))
	}
	onArchive, err := header(ctx, archive, anchor)
	if err != nil {
		return nil, fmt.Errorf("read the anchor %d on the archive endpoint: %s; nothing was written",
			anchor, nodeAnswer(err))
	}
	if onArchive.Hash() != onConfigured.Hash() {
		return nil, fmt.Errorf("%w: block %d is %s there and %s on the configured node; check that -archive is "+
			"an archive node of this network; nothing was written",
			ErrArchiveDisagrees, anchor, onArchive.Hash().Hex(), onConfigured.Hash().Hex())
	}
	if onConfigured.Time > math.MaxInt64 {
		return nil, fmt.Errorf("the anchor's timestamp %d is past any time the scanner stores", onConfigured.Time)
	}
	result.Anchor, result.AnchorHash = int64(anchor), onConfigured.Hash().Hex() //nolint:gosec // G115: at most the head, checked above
	result.AnchorParent = onConfigured.ParentHash.Hex()
	result.AnchorTime = time.Unix(int64(onConfigured.Time), 0).UTC()
	return onConfigured, nil
}

// As the scanner tracks them, lowercased and checked, and the network's ERC-20 tokens whatever their status.
func reanchorSubjects(db *gorm.DB, blockchainID uuid.UUID) ([]common.Address, []reanchorToken, error) {
	stored, err := scan.TrackedAddresses(db, blockchainID)
	if err != nil {
		return nil, nil, err
	}
	addresses := make([]common.Address, 0, len(stored))
	for _, address := range stored {
		if !common.IsHexAddress(strings.TrimSpace(address)) {
			return nil, nil, fmt.Errorf("tracked address %q is not an EVM address; nothing was written", address)
		}
		addresses = append(addresses, common.HexToAddress(strings.TrimSpace(address)))
	}
	slices.SortFunc(addresses, func(a, b common.Address) int { return a.Cmp(b) })
	addresses = slices.Compact(addresses)
	var tokens []reanchorToken
	if err := db.Raw(`
		SELECT id, identity->>'contract_address' AS contract
		  FROM chain_assets
		 WHERE blockchain_id = ? AND standard = 'evm_erc20'
		 ORDER BY contract
	`, blockchainID).Scan(&tokens).Error; err != nil {
		return nil, nil, fmt.Errorf("load the network's tokens: %w", err)
	}
	for _, token := range tokens {
		if !common.IsHexAddress(token.Contract) {
			return nil, nil, fmt.Errorf("token %s has no contract address; nothing was written", token.ID)
		}
	}
	return addresses, tokens, nil
}

// Native balance, nonce and every token balance at both ends; each difference names its address and asset.
func compareEnds(
	ctx context.Context, archive reanchorNode, addresses []common.Address, tokens []reanchorToken,
	before, after common.Hash, beforePosition, afterPosition int64,
) ([]string, int, error) {
	reads := 0
	var moved []string
	for _, address := range addresses {
		type end struct {
			native *big.Int
			nonce  uint64
			tokens []*big.Int
		}
		var ends [2]end
		for i, hash := range []common.Hash{before, after} {
			position := []int64{beforePosition, afterPosition}[i]
			failed := func(what string, err error) error {
				return fmt.Errorf("read the %s of %s at block %d on the archive endpoint: %s; it must serve state "+
					"at both ends of the gap (an archive node); nothing was written", what, address.Hex(), position,
					nodeAnswer(err))
			}
			native, err := retried(ctx, func(ctx context.Context) (*big.Int, error) {
				return archive.BalanceAtCanonicalHash(ctx, address, hash)
			})
			reads++
			if err != nil {
				return nil, reads, failed("native balance", err)
			}
			nonce, err := retried(ctx, func(ctx context.Context) (uint64, error) {
				return archive.NonceAtCanonicalHash(ctx, address, hash)
			})
			reads++
			if err != nil {
				return nil, reads, failed("nonce", err)
			}
			ends[i] = end{native: native, nonce: nonce}
			for _, token := range tokens {
				contract := common.HexToAddress(token.Contract)
				balance, err := retried(ctx, func(ctx context.Context) (*big.Int, error) {
					return archive.ERC20BalanceAtCanonicalHash(ctx, address, contract, hash)
				})
				reads++
				if err != nil {
					return nil, reads, failed("balance of token "+token.Contract, err)
				}
				ends[i].tokens = append(ends[i].tokens, balance)
			}
		}
		if ends[0].native.Cmp(ends[1].native) != 0 {
			moved = append(moved, fmt.Sprintf("%s native %s -> %s", address.Hex(), ends[0].native, ends[1].native))
		}
		if ends[0].nonce != ends[1].nonce {
			moved = append(moved, fmt.Sprintf("%s nonce %d -> %d", address.Hex(), ends[0].nonce, ends[1].nonce))
		}
		for i, token := range tokens {
			if ends[0].tokens[i].Cmp(ends[1].tokens[i]) != 0 {
				moved = append(moved, fmt.Sprintf("%s token %s %s -> %s", address.Hex(), token.Contract,
					ends[0].tokens[i], ends[1].tokens[i]))
			}
		}
	}
	return moved, reads, nil
}

// The newest token transfer this deployment recorded before the gap must come back through the same filters,
// or an endpoint that answers every log query with nothing would prove any gap empty.
func logControl(ctx context.Context, db *gorm.DB, archive reanchorNode, blockchainID uuid.UUID, start int64) (string, error) {
	var recorded []struct {
		Position  int64  `gorm:"column:block_position"`
		BlockHash string `gorm:"column:block_hash"`
		Contract  string `gorm:"column:contract"`
		LogIndex  int64  `gorm:"column:log_index"`
		Address   string `gorm:"column:address"`
		Received  bool   `gorm:"column:received"`
	}
	if err := db.Raw(`
		WITH newest AS (
			SELECT id, block_position, block_hash, metadata
			  FROM chain_events
			 WHERE blockchain_id = ? AND event_kind = ? AND status = 'canonical' AND block_position < ?
			   AND metadata->>'log_index' IS NOT NULL AND metadata->>'contract_address' IS NOT NULL
			 ORDER BY block_position DESC, id
			 LIMIT 1
		)
		SELECT newest.block_position, newest.block_hash, newest.metadata->>'contract_address' AS contract,
		       (newest.metadata->>'log_index')::bigint AS log_index, effect.address, effect.amount > 0 AS received
		  FROM newest
		  JOIN chain_effects AS effect ON effect.event_id = newest.id AND effect.blockchain_id = ?
		 ORDER BY effect.effect_index
	`, blockchainID, chainevm.EventKindERC20Transfer, start, blockchainID).Scan(&recorded).Error; err != nil {
		return "", fmt.Errorf("load a recorded token transfer to check the archive endpoint's logs with: %w", err)
	}
	if len(recorded) == 0 {
		return "none: this network recorded no token transfer before the gap, so only balances and nonces " +
			"bind the logs", nil
	}
	for _, party := range recorded {
		query := transferQuery(uint64(party.Position), uint64(party.Position), //nolint:gosec // G115: chain_events holds positions >= 0
			[]common.Address{common.HexToAddress(party.Contract)}, []common.Address{common.HexToAddress(party.Address)},
			party.Received)
		logs, err := retried(ctx, func(ctx context.Context) ([]types.Log, error) { return archive.FilterLogs(ctx, query) })
		if err != nil {
			return "", fmt.Errorf("%w: eth_getLogs at block %d: %s; use an endpoint that answers eth_getLogs "+
				"with topic filters; nothing was written", ErrLogControlFailed, party.Position, nodeAnswer(err))
		}
		if !slices.ContainsFunc(logs, func(log types.Log) bool {
			//nolint:gosec // G115: a wrapped index is negative and matches no stored one
			return strings.EqualFold(log.BlockHash.Hex(), party.BlockHash) && int64(log.Index) == party.LogIndex &&
				strings.EqualFold(log.Address.Hex(), party.Contract)
		}) {
			return "", fmt.Errorf("%w: the transfer of token %s at block %d (log %d, %s) is missing from its "+
				"answer; use an endpoint that serves every log; nothing was written", ErrLogControlFailed,
				party.Contract, party.Position, party.LogIndex, party.Address)
		}
	}
	return fmt.Sprintf("the transfer of token %s at block %d (log %d) came back for both its parties",
		recorded[0].Contract, recorded[0].Position, recorded[0].LogIndex), nil
}

// Every listed-token Transfer from or to a tracked address over [start, anchor], in spans and address batches.
func gapTransfers(
	ctx context.Context, archive reanchorNode, progress io.Writer, addresses []common.Address,
	tokens []reanchorToken, start, anchor int64, span uint64,
) ([]string, int, error) {
	contracts := make([]common.Address, 0, len(tokens))
	for _, token := range tokens {
		contracts = append(contracts, common.HexToAddress(token.Contract))
	}
	var hits []string
	calls, spans, last := 0, 0, uint64(anchor) //nolint:gosec // G115: anchor >= start >= 1
	if anchor < start {
		return nil, 0, nil
	}
	for from := uint64(start); ; { //nolint:gosec // G115: wedgedCheckpoint held start above 0
		to := last
		if span-1 < last-from {
			to = from + span - 1
		}
		for batch := range slices.Chunk(addresses, reanchorTopicBatch) {
			for _, received := range []bool{false, true} {
				query := transferQuery(from, to, contracts, batch, received)
				logs, err := retried(ctx, func(ctx context.Context) ([]types.Log, error) {
					return archive.FilterLogs(ctx, query)
				})
				calls++
				if err != nil {
					return hits, calls, fmt.Errorf("eth_getLogs over blocks [%d, %d] on the archive endpoint: %s; "+
						"if it limits the range, set -log-span to its limit; nothing was written", from, to,
						nodeAnswer(err))
				}
				for _, log := range logs {
					hits = append(hits, fmt.Sprintf("block %d tx %s token %s log %d", log.BlockNumber,
						log.TxHash.Hex(), log.Address.Hex(), log.Index))
				}
			}
		}
		if spans++; spans%100 == 0 || to == last {
			fmt.Fprintf(progress, "logs through block %d: %d call(s), %d transfer(s) touching a tracked address\n",
				to, calls, len(hits))
		}
		if to == last {
			return hits, calls, nil
		}
		from = to + 1
	}
}

func transferQuery(from, to uint64, contracts, parties []common.Address, received bool) ethereum.FilterQuery {
	topics := make([]common.Hash, 0, len(parties))
	for _, party := range parties {
		topics = append(topics, common.BytesToHash(party.Bytes()))
	}
	query := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to), Addresses: contracts,
		Topics: [][]common.Hash{{erc20Transfer}, topics},
	}
	if received {
		query.Topics = [][]common.Hash{{erc20Transfer}, nil, topics}
	}
	return query
}

func writeReanchor(
	tx *gorm.DB, request ReanchorRequest, checkpoint reanchorCheckpoint, anchor *types.Header,
	addresses []common.Address, tokens []reanchorToken, result *ReanchorResult,
) error {
	if err := tx.Exec(`SET LOCAL lock_timeout = '10s'`).Error; err != nil {
		return fmt.Errorf("bound the checkpoint lock: %w", err)
	}
	metadata := map[string]any{"reanchored_from": checkpoint.NextPosition}
	if checkpoint.TraceMethod != "" {
		// A restart reads the network's trace method from the checkpoint's last block.
		metadata[chainevm.TraceMethodKey] = checkpoint.TraceMethod
	}
	block, err := scan.EnsureAnchorBlock(tx, request.BlockchainID, chainevm.Stream, scan.BlockHeader{
		Position: anchor.Number.Uint64(), Hash: anchor.Hash().Hex(), ParentHash: anchor.ParentHash.Hex(),
		BlockTime: result.AnchorTime, Metadata: metadata,
	})
	if err != nil {
		return fmt.Errorf("store the anchor block %d: %w; nothing was written", result.Anchor, err)
	}
	// Every step that moves the scanner bumps version. Stale until the scanner commits the block after the anchor,
	// so payouts and sweeps wait for that step.
	moved := tx.Exec(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?, version = version + 1,
		       observed_position = ?, observed_hash = ?, safe_position = NULL, safe_hash = NULL,
		       finalized_position = ?, finalized_hash = ?, node_heads_observed_at = clock_timestamp(),
		       scanner_stale = true, scanner_lag = ?, last_error = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND version = ? AND halted_at IS NULL
	`, result.Anchor+1, block.ID, result.AnchorHash, int64(result.Observed), result.observedHash, //nolint:gosec // G115: checkAnchor held it to MaxInt64
		int64(result.Finalized), result.finalizedHash, int64(result.Observed)-result.Anchor, //nolint:gosec // G115: checkAnchor held both to MaxInt64
		checkpoint.ID, checkpoint.Version)
	if moved.Error != nil {
		return fmt.Errorf("move checkpoint %s: %w; nothing was written, run it again", checkpoint.ID, moved.Error)
	}
	if moved.RowsAffected != 1 {
		var now reanchorCheckpoint
		_ = tx.Raw(`SELECT next_position, version, halted_at FROM chain_sync_checkpoints WHERE id = ?`,
			checkpoint.ID).Scan(&now).Error
		return fmt.Errorf("%w: it was at version %d waiting on block %d, now version %d at %d (halted: %t); "+
			"nothing was written: run it again if it is still waiting", ErrReanchorStateMoved, checkpoint.Version,
			checkpoint.NextPosition, now.Version, now.NextPosition, now.HaltedAt != nil)
	}
	// Under the row lock the update took, which wallet activation also takes.
	nowAddresses, nowTokens, err := reanchorSubjects(tx, request.BlockchainID)
	if err != nil {
		return err
	}
	if !slices.Equal(nowAddresses, addresses) || !slices.Equal(nowTokens, tokens) {
		return fmt.Errorf("%w: %d address(es) and %d token(s) now, %d and %d proven; nothing was written: run it "+
			"again", ErrTrackedAddressesMoved, len(nowAddresses), len(nowTokens), len(addresses), len(tokens))
	}

	auditID, err := recordAuditTx(tx, auditEntry{
		Operator: request.Operator, Action: "chain_sync_checkpoint.reanchor",
		TargetType: "chain_sync_checkpoint", TargetID: checkpoint.ID.String(),
		Before: map[string]any{
			"next_position": checkpoint.NextPosition, "last_block_id": checkpoint.LastBlockID,
			"last_block_hash": checkpoint.LastBlockHash, "last_error": checkpoint.LastError,
			"version": checkpoint.Version,
		},
		After: map[string]any{
			"next_position": result.Anchor + 1, "last_block_id": block.ID, "last_block_hash": result.AnchorHash,
			"version": checkpoint.Version + 1,
		},
		Metadata: map[string]any{
			"reason": request.Reason, "blockchain_id": request.BlockchainID.String(),
			"gap_from": checkpoint.NextPosition, "gap_to": result.Anchor,
			"anchor_parent_hash": result.AnchorParent, "configured_finalized": result.Finalized,
			"archive_host": result.ArchiveHost, "tracked_addresses": result.Addresses,
			"tracked_addresses_sha256": result.AddressDigest, "tokens": result.Tokens,
			"state_reads": result.StateReads, "log_calls": result.LogCalls, "log_span": result.LogSpan,
			"log_control": result.LogControl,
		},
	})
	if err != nil {
		return err
	}
	result.AnchorBlockID, result.AuditEventID = block.ID, auditID
	return nil
}

func header(ctx context.Context, node reanchorNode, position uint64) (*types.Header, error) {
	found, err := retried(ctx, func(ctx context.Context) (*types.Header, error) {
		return node.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	})
	if err == nil && (found == nil || found.Number == nil || found.Number.Uint64() != position) {
		err = fmt.Errorf("the node answered another block for %d", position)
	}
	return found, err
}

func tagHeader(ctx context.Context, node reanchorNode, tag gethrpc.BlockNumber) (*types.Header, error) {
	found, err := retried(ctx, func(ctx context.Context) (*types.Header, error) {
		return node.HeaderByNumber(ctx, big.NewInt(int64(tag)))
	})
	if err == nil && (found == nil || found.Number == nil || !found.Number.IsUint64()) {
		err = errors.New("the node answered no block")
	}
	return found, err
}

// A node that never answers is refused by name, not waited on.
func retried[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	try := func() (T, error) {
		call, cancel := context.WithTimeout(ctx, reanchorCallTimeout)
		defer cancel()
		return read(call)
	}
	value, err := try()
	for _, delay := range reanchorRetryDelays {
		if err == nil || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		value, err = try()
	}
	return value, err
}

// The node's own words where it gave some; the client never prints the endpoint, which may carry a key.
func nodeAnswer(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("the node did not answer within %s", reanchorCallTimeout)
	}
	if rpcErr, ok := errors.AsType[gethrpc.Error](err); ok {
		return fmt.Sprintf("the node answered %d %q", rpcErr.ErrorCode(), truncate(rpcErr.Error(), 300))
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return fmt.Sprintf("the node answered HTTP %d", status.HTTPStatusCode())
	}
	return truncate(err.Error(), 300)
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}

// Only the host is shown or stored: the path or query of a provider URL often carries its key.
func endpointHost(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", errors.New("-archive, or " + ArchiveURLSetting + " or its _FILE when -archive is left out, must be " +
			"the http(s) URL of an archive node of this network")
	}
	return parsed.Hostname(), nil
}

func addressDigest(addresses []common.Address) string {
	digest := sha256.New()
	for _, address := range addresses {
		digest.Write(address.Bytes())
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// The process list shows every argument to every local user: a door's node URL, whose path or query may carry a
// provider key, may come from a setting (or NAME_FILE, read at startup) instead of its flag.
const ArchiveURLSetting = "FIATLESS_ARCHIVE_URL"

func flagOrSetting(flagValue, setting string) string {
	if flagValue != "" {
		return flagValue
	}
	return strings.TrimSpace(os.Getenv(setting))
}

func runReanchor(ctx context.Context, db *gorm.DB, nodes ReanchorNodeOpener, output io.Writer, args []string) error {
	set := flag.NewFlagSet("reanchor", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("network", "", "network id")
	anchor := set.String("anchor", "", "a block the network's configured node has finalized")
	archive := set.String("archive", "", "an archive node of the network")
	span := set.Uint64("log-span", DefaultReanchorLogSpan, "blocks per eth_getLogs call")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why the gap may be skipped")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	*archive = flagOrSetting(*archive, ArchiveURLSetting)
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-network must be a network uuid: %w", err)
	}
	position, err := strconv.ParseUint(*anchor, 10, 64)
	if err != nil {
		return fmt.Errorf("-anchor must be a block number: %w", err)
	}
	if *span == 0 {
		return errors.New("-log-span must be at least 1 block")
	}
	who, err := terminalOperator(*operator)
	if err != nil {
		return err
	}
	if err := terminalReason(*reason); err != nil {
		return err
	}
	done, err := Reanchor(ctx, db, nodes, ReanchorRequest{
		BlockchainID: blockchainID, Anchor: position, ArchiveURL: *archive, LogSpan: *span,
		Operator: who, Reason: *reason, Progress: output,
	})
	if err != nil {
		return err
	}
	since := "never"
	if done.LastSuccess != nil {
		since = done.LastSuccess.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(output, `re-anchored the live scanner of chain %s (checkpoint %s)
  waited on:       %s (last successful step %s)
  last scanned:    block %d %s
  anchor:          block %d %s (parent %s, time %s)
                   finalized on the configured node (finalized %d, head %d), the same on %s
  gap skipped:     [%d, %d], %d blocks
  proof:           %d tracked address(es) (sha256 %s) and %d token(s) %v
                   %d state read(s): native, nonce and each token equal at blocks %d and %d
                   %d eth_getLogs call(s) in %d-block spans: no token transfer touches a tracked address
                   log control: %s
  wrote:           anchor block %s; checkpoint version %d -> %d, next position %d -> %d, stale until it scans
  audit event:     %s

The scanner reads block %d at its next cycle; payouts and sweeps on this network
wait until it has. The skipped blocks are never read: the proof shows they hold
nothing of this deployment's.
`, done.BlockchainID, done.CheckpointID, done.WaitedOn, since, done.LastScanned, done.LastScannedHash,
		done.Anchor, done.AnchorHash, done.AnchorParent, done.AnchorTime.Format(time.RFC3339),
		done.Finalized, done.Observed, done.ArchiveHost,
		done.LastScanned+1, done.Anchor, done.Anchor-done.LastScanned,
		done.Addresses, done.AddressDigest, len(done.Tokens), done.Tokens,
		done.StateReads, done.LastScanned, done.Anchor, done.LogCalls, *span, done.LogControl,
		done.AnchorBlockID, done.VersionBefore, done.VersionBefore+1, done.LastScanned+1, done.Anchor+1,
		done.AuditEventID, done.Anchor+1)
	return nil
}
