package tron

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/javaproto"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

// Cheap mode reads a range of blocks in one call, the Transfer logs of the listed tokens over it in another, and the
// infos of only the transactions that touch a watched address: 80 + 255 credits a range and 80 a transaction, where
// a full read costs 1,080 a block.
const (
	RangeBlocks = 10
	// One head read a range: the scanner never runs more than a range behind the head it was told.
	CheapHeadsEvery = RangeBlocks * 3 * time.Second
	// Between two head reads the head moves 11 blocks about as often as 10: no range of the rest pays its own calls.
	maxRangeBlocks = 2*RangeBlocks - 1
	// A range's blocks are served once and within this, so a wallet created later never misses its first payment.
	cachedFor = time.Minute
	// A block's infos stay this long past the last one read or reused, served or not: a range starting lower reads the
	// block again after a prefetch served it, and a cut read resumes past them.
	infosKeptFor = 10 * time.Minute
	// Kept as wire bytes, so this is the heap they hold: decoded, a node's empty entries hold some sixty times more.
	infosKeptBytes = 64 << 20
)

// The scanner's named waits on a cheap read.
const (
	// No JSON-RPC address is known for eth_getLogs.
	NodeLogsUnconfigured = "tron_node_logs_unconfigured"
	// A log names a block or transaction the read range does not hold: another fork, or another node's answer.
	NodeLogsUnmatched = "tron_node_logs_unmatched"
	// The logs node is behind the blocks' node: its head is below the range, or its answer stopped short of a transfer.
	NodeLogsBehind = "tron_node_logs_behind"
	// A block holds more listed transfers than one eth_getLogs answer lists, and its infos were refused.
	NodeLogsTooMany = "tron_node_logs_too_many"
)

var errRangeBusy = errors.New("a prefetch reads no Tron range: the step reads the block itself")

type RangeRPC interface {
	GetBlockRange(ctx context.Context, from, to int64) ([]*api.BlockExtention, error)
	GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error)
}

type LogReader interface {
	Head(ctx context.Context) (uint64, error)
	Logs(ctx context.Context, from, to uint64, contracts []string, topic string) ([]jsonrpc.Log, error)
	BlockHash(ctx context.Context, number uint64) (string, error)
}

// What a cheap read must not miss: the addresses the scanner keeps, and every TRC-20 contract the network lists.
type Watched struct {
	Addresses map[string]struct{}
	// Base58check.
	Contracts []string
}

type CheapReads struct {
	// True while the node's plan serves only cheap reads; asked at every read.
	Cheap  func() bool
	Ranges RangeRPC
	// Nil when no JSON-RPC address is known: a cheap read then waits, naming LogsSetting.
	Logs        LogReader
	LogsSetting string
	Watched     func(ctx context.Context) (Watched, error)
}

type cachedBlock struct {
	envelope scan.BlockEnvelope[Observation]
	at       time.Time
}

type keptInfos struct {
	byTxID map[string][]byte
	at     time.Time
	bytes  int
}

func (s *RPCSource) cheapMode() bool { return s.cheap != nil && s.cheap.Cheap() }

// A scanner's block comes from a range read of up to RangeBlocks, ending at the last head read; a history read is its
// block alone.
func (s *RPCSource) cheapBlock(ctx context.Context, position uint64, head bool) (scan.BlockEnvelope[Observation], error) {
	if !head {
		envelopes, err := s.cheapRange(ctx, position, 1, false)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, err
		}
		return envelopes[0], nil
	}
	if envelope, ok := s.served(position); ok {
		return envelope, nil
	}
	// A prefetch takes only what a step's range read left: on a spent plan its own would be cut, the step paying again.
	if httpclient.IsBackground(ctx) {
		return scan.BlockEnvelope[Observation]{}, errRangeBusy
	}
	s.rangeMu.Lock()
	defer s.rangeMu.Unlock()
	// A read that waited here may find its block in the range the one before it read.
	if envelope, ok := s.served(position); ok {
		return envelope, nil
	}
	span := uint64(1)
	s.headsMu.Lock()
	if observed := s.heads.Observed.Position; observed >= position {
		span = min(maxRangeBlocks, observed-position+1)
	}
	s.headsMu.Unlock()
	envelopes, err := s.cheapRange(ctx, position, span, true)
	if err != nil && len(envelopes) == 0 {
		return scan.BlockEnvelope[Observation]{}, err
	}
	// A cut read keeps every block it finished for the next; a whole one serves the first now.
	kept := envelopes[1:]
	if err != nil {
		kept = envelopes
	}
	now := s.clock()
	s.cacheMu.Lock()
	for cached := range s.cached {
		if cached >= position {
			delete(s.cached, cached)
		}
	}
	for _, envelope := range kept {
		s.cached[envelope.Position] = cachedBlock{envelope: envelope, at: now}
	}
	s.cacheMu.Unlock()
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	return envelopes[0], nil
}

// Prefetches ask out of order, so only the block served and those past their time leave the cache.
func (s *RPCSource) served(position uint64) (scan.BlockEnvelope[Observation], bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := s.clock()
	for stale, cached := range s.cached {
		if now.Sub(cached.at) >= cachedFor {
			delete(s.cached, stale)
		}
	}
	cached, ok := s.cached[position]
	delete(s.cached, position)
	return cached.envelope, ok
}

// The blocks [from, from+span) that the node holds, each with the observations of the transactions a watched address
// is party to, built from their own infos exactly as a full read builds them.
func (s *RPCSource) cheapRange(
	ctx context.Context, from, span uint64, head bool,
) ([]scan.BlockEnvelope[Observation], error) {
	if span > maxRangeBlocks || from > math.MaxInt64-maxRangeBlocks {
		return nil, fmt.Errorf("Tron blocks from %d exceed the node range", from)
	}
	blocks, err := s.cheap.Ranges.GetBlockRange(ctx, int64(from), int64(from+span))
	if err != nil {
		return nil, namedIfTooLarge(fmt.Errorf("read Tron blocks [%d, %d): %w", from, from+span, err))
	}
	if len(blocks) == 0 || uint64(len(blocks)) > span {
		return nil, fmt.Errorf("Tron node answered %d blocks for the %d asked from %d", len(blocks), span, from)
	}
	headers := make([]scan.BlockHeader, len(blocks))
	for index, block := range blocks {
		header, err := rootedHeaderOf(block)
		if err != nil {
			return nil, err
		}
		if header.Position != from+uint64(index) {
			return nil, fmt.Errorf("Tron node returned block %d for position %d", header.Position, from+uint64(index))
		}
		if index > 0 && header.ParentHash != headers[index-1].Hash {
			return nil, fmt.Errorf("Tron blocks %d and %d of one range are on different chains", header.Position-1,
				header.Position)
		}
		headers[index] = header
	}
	// After the blocks: a wallet that any payment in them reached was created before they existed.
	watched, err := s.cheap.Watched(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the Tron addresses and tokens a cheap read watches: %w", err)
	}
	logged, logsReach, last, err := s.cheapLogs(ctx, from, headers, blocks, watched)
	if errors.Is(err, jsonrpc.ErrTooManyResults) {
		envelope, err := s.cheapInFull(ctx, headers[0], blocks[0], head)
		if err != nil {
			return nil, err
		}
		return []scan.BlockEnvelope[Observation]{envelope}, nil
	}
	if err != nil {
		return nil, err
	}
	// Only the blocks the logs answer covers; the rest are read again.
	blocks = blocks[:last-from+1]
	envelopes := make([]scan.BlockEnvelope[Observation], 0, len(blocks))
	for index, block := range blocks {
		envelope, err := s.cheapObserve(ctx, headers[index], block, watched, logged, logsReach, head)
		if err != nil {
			// Only a cut returns the blocks it finished, and only up to the logs answer's reach: past it, a refusal or a
			// later block may show the answer stopped short of them.
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
				for len(envelopes) > 0 && int64(envelopes[len(envelopes)-1].Position) > logsReach { //nolint:gosec // G115: cheapRange kept the range within int64
					envelopes = envelopes[:len(envelopes)-1]
				}
				return envelopes, err
			}
			return nil, err
		}
		envelopes = append(envelopes, envelope)
	}
	return envelopes, nil
}

// The Transfer logs of the listed tokens, by transaction, each checked against the block read at its number; the last
// block the answer reaches; and the last block it covers, where the range ends.
func (s *RPCSource) cheapLogs(
	ctx context.Context, from uint64, headers []scan.BlockHeader, blocks []*api.BlockExtention, watched Watched,
) (map[string][]jsonrpc.Log, int64, uint64, error) {
	last := headers[len(headers)-1].Position
	if len(watched.Contracts) == 0 {
		return nil, int64(last), last, nil //nolint:gosec // G115: cheapRange kept the range within int64
	}
	if s.cheap.Logs == nil {
		return nil, 0, 0, &scan.ReadFailure{Reason: NodeLogsUnconfigured, Err: fmt.Errorf("the Tron node's plan serves "+
			"only cheap reads, which read token transfers over JSON-RPC, and no JSON-RPC address is known for "+
			"TRON_NODE_ADDRESS: set %s to the provider's JSON-RPC URL and recreate the api", s.cheap.LogsSetting)}
	}
	filter := make([]string, 0, len(watched.Contracts))
	asked := map[string]bool{}
	for _, contract := range watched.Contracts {
		word, err := logWord(contract)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("listed Tron token %s: %w", contract, err)
		}
		filter = append(filter, word)
		asked[word] = true
	}
	// Asked before the logs: java-tron cuts a logs answer at its own head with no error, so the range ends there.
	logsHead, err := s.cheap.Logs.Head(ctx)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read the Tron JSON-RPC node's head: %w", err)
	}
	if logsHead < from {
		return nil, 0, 0, &scan.ReadFailure{Reason: NodeLogsBehind, Err: fmt.Errorf("the Tron JSON-RPC node's head "+
			"is block %d, below block %d of the blocks read: it is behind the gRPC node, or %s names another "+
			"network's node; the scanner reads the block again", logsHead, from, s.cheap.LogsSetting)}
	}
	last = min(last, logsHead)
	logs, err := s.cheap.Logs.Logs(ctx, from, last, filter, TRC20TransferTopic)
	// java-tron refuses an answer past 10,000 logs and never cuts one: the range halves down to one block.
	for errors.Is(err, jsonrpc.ErrTooManyResults) && last > from {
		last = from + (last-from)/2
		logs, err = s.cheap.Logs.Logs(ctx, from, last, filter, TRC20TransferTopic)
	}
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read Tron token transfers over blocks [%d, %d]: %w", from, last, err)
	}
	listed := make([]map[string]bool, len(blocks))
	for index, block := range blocks {
		listed[index] = make(map[string]bool, len(block.Transactions))
		for _, transaction := range block.Transactions {
			listed[index][hex.EncodeToString(transaction.GetTxid())] = true
		}
	}
	byTransaction := map[string][]jsonrpc.Log{}
	reach := int64(from) - 1 //nolint:gosec // G115: cheapRange kept the range within int64
	for _, log := range logs {
		number, numberErr := log.Number()
		blockHash, hashErr := chainhash.Block(chainhash.Tron, log.BlockHash)
		txID, txErr := chainhash.Transaction(chainhash.Tron, log.TransactionHash)
		// A log counts only with the hash of the block read at its number, and in a transaction that block lists. A
		// refusal names the check that failed, never a field's text: a provider's page may carry the node's key.
		var unmatched string
		switch {
		case numberErr != nil || hashErr != nil || txErr != nil:
			unmatched = "a log with an unreadable block number, block hash or transaction id"
		case log.Removed:
			unmatched = "a removed log"
		case number < from || number > last:
			unmatched = fmt.Sprintf("a log of block %d", number)
		case !asked[strings.ToLower(log.Address)]:
			unmatched = "a log of a token it was not asked for"
		case blockHash != headers[number-from].Hash:
			unmatched = fmt.Sprintf("a log of block %d %s, which the blocks read hold as %s", number, blockHash,
				headers[number-from].Hash)
		case !listed[number-from][txID]:
			unmatched = fmt.Sprintf("a log of transaction %s, which block %d does not list", txID, number)
		}
		if unmatched != "" {
			return nil, 0, 0, &scan.ReadFailure{Reason: NodeLogsUnmatched, Err: fmt.Errorf("the Tron JSON-RPC answer "+
				"for blocks [%d, %d] holds %s: the logs and the blocks came from different forks or nodes; the "+
				"scanner reads them again", from, last, unmatched)}
		}
		byTransaction[txID] = append(byTransaction[txID], log)
		reach = max(reach, int64(number)) //nolint:gosec // G115: the check held it within the range
	}
	// Logs prove only the blocks they name: past them, the node must hold the block read at the range's end.
	if reach < int64(last) { //nolint:gosec // G115: cheapRange kept the range within int64
		named, err := s.cheap.Logs.BlockHash(ctx, last)
		if err != nil {
			// Null is a pool's node behind the one that named the head; any other failure, such as a provider that
			// does not serve the method, is no proof of the range either.
			reason := NodeLogsUnmatched
			if errors.Is(err, jsonrpc.ErrNoResult) {
				reason = NodeLogsBehind
			}
			return nil, 0, 0, &scan.ReadFailure{Reason: reason, Err: fmt.Errorf("read the Tron JSON-RPC node's block "+
				"%d to prove the range's end: %w; the scanner reads the range again", last, err)}
		}
		if held, err := chainhash.Block(chainhash.Tron, named); err != nil || held != headers[last-from].Hash {
			return nil, 0, 0, &scan.ReadFailure{Reason: NodeLogsUnmatched, Err: fmt.Errorf("the Tron JSON-RPC node "+
				"holds block %d as %s, and the blocks read hold %s: it is on another fork, or %s names another "+
				"network's node; the scanner reads the range again", last, cmp.Or(held, "an unreadable hash"),
				headers[last-from].Hash, s.cheap.LogsSetting)}
		}
	}
	return byTransaction, reach, last, nil
}

// A block holding more listed transfers than one eth_getLogs answer lists is read as a full read reads it, where the
// plan serves its infos; cheap plans do not.
func (s *RPCSource) cheapInFull(
	ctx context.Context, header scan.BlockHeader, block *api.BlockExtention, head bool,
) (scan.BlockEnvelope[Observation], error) {
	infos, err := s.rpc.GetTransactionInfoByBlockNum(ctx, int64(header.Position)) //nolint:gosec // G115: cheapRange kept the range within int64
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodeLogsTooMany, Err: fmt.Errorf(
			"Tron block %d holds more transfers of the listed tokens than one eth_getLogs answer lists (10,000), and "+
				"its transaction infos were refused: %w; read Tron through a plan or node that serves them, see "+
				"https://devforth.github.io/fiatless/operate/connect/tron#small-plans", header.Position, err)}
	}
	return s.observeInfos(header, block, infos, head)
}

// One block of a cheap range: the transactions a watched address is party to, each with the info the node gives by its
// id, through the full read's own loop.
func (s *RPCSource) cheapObserve(
	ctx context.Context, header scan.BlockHeader, block *api.BlockExtention, watched Watched,
	logged map[string][]jsonrpc.Log, logsReach int64, head bool,
) (scan.BlockEnvelope[Observation], error) {
	wanted := map[string]bool{}
	own := map[string]bool{}
	// In block order: the wanted transactions, and direct calls to a listed token past the logs answer's reach, which
	// show whether that answer stopped short.
	var read []string
	for index, transaction := range block.Transactions {
		txID := hex.EncodeToString(transaction.GetTxid())
		// An info that moves nothing: the body alone decides the parties, as the full read decides them.
		bare := map[string]*core.TransactionInfo{txID: {Id: transaction.GetTxid(), Result: core.TransactionInfo_SUCESS}}
		candidate, include, err := observationOf(header, uint64(index), transaction, bare)
		switch {
		case errors.Is(err, javaproto.ErrRefused) && s.passUnreadable[txID] == header.Hash:
			continue
		case errors.Is(err, javaproto.ErrRefused):
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: ContractUnreadable,
				Err: fmt.Errorf("Tron block %d %s: %w", header.Position, header.Hash, err)}
		case err != nil:
			return scan.BlockEnvelope[Observation]{}, namedIfTooLarge(err)
		}
		_, sender := watched.Addresses[candidate.From]
		_, recipient := watched.Addresses[derefAddress(candidate.To)]
		// Not included: no readable payer, and only its own info says whether it charged one.
		wanted[txID] = !include || sender || recipient || logNamesWatched(logged[txID], watched)
		own[txID] = sender
		past := int64(header.Position) > logsReach //nolint:gosec // G115: cheapRange kept the range within int64
		if wanted[txID] || past && slices.Contains(watched.Contracts, derefAddress(candidate.To)) {
			read = append(read, txID)
		}
	}
	byTxID := make(map[string]*core.TransactionInfo, len(read))
	for _, txID := range read {
		info, err := s.infoByID(ctx, header, txID, own[txID])
		if err != nil {
			if errors.Is(err, errInfoMissing) && head {
				return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodeInfosUnkept, Err: fmt.Errorf(
					"%w: java-tron keeps transaction infos only with storage.transHistory.switch on; turn it on, or "+
						"point TRON_NODE_ADDRESS at a node that keeps them", err)}
			}
			return scan.BlockEnvelope[Observation]{}, err
		}
		// A pool may answer the head and the logs from different nodes: a transfer past the answer's last block shows it.
		if int64(header.Position) > logsReach && logsAListedTransfer(info, watched.Contracts) { //nolint:gosec // G115: cheapRange kept the range within int64
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodeLogsBehind, Err: fmt.Errorf(
				"Tron block %d holds a transfer of a listed token in transaction %s that the JSON-RPC logs answer, "+
					"which stopped at block %d, does not: the JSON-RPC node is behind the gRPC one; the scanner reads "+
					"the range again", header.Position, txID, logsReach)}
		}
		if wanted[txID] {
			byTxID[txID] = info
		}
	}
	return s.observe(header, block, byTxID, wanted, head)
}

// A transaction's info by its id, from the block the range read holds it in. Our own sends draw on the payouts'
// reserve: their settlement must not wait behind deposits.
func (s *RPCSource) infoByID(
	ctx context.Context, header scan.BlockHeader, txID string, own bool,
) (*core.TransactionInfo, error) {
	if info := s.keptInfo(header.Hash, txID); info != nil {
		return info, nil
	}
	id, err := hex.DecodeString(txID)
	if err != nil {
		return nil, err
	}
	if own {
		ctx = credits.Reserve(ctx)
	}
	info, err := s.cheap.Ranges.GetTransactionInfoByID(ctx, id)
	if err != nil {
		return nil, namedIfTooLarge(fmt.Errorf("read Tron transaction info %s: %w", txID, err))
	}
	if hex.EncodeToString(info.GetId()) != txID {
		return nil, fmt.Errorf("Tron block %d transaction %s %w", header.Position, txID, errInfoMissing)
	}
	if info.GetBlockNumber() != int64(header.Position) || stampedElsewhere(info, header) { //nolint:gosec // G115: cheapRange kept the range within int64
		return nil, fmt.Errorf("Tron node placed transaction %s in block %d stamped %d, and the range read lists it in "+
			"block %d stamped %d: %w; the scanner reads the block again", txID,
			info.GetBlockNumber(), info.GetBlockTimeStamp(), header.Position, header.BlockTime.UnixMilli(), ErrAnotherFork)
	}
	trim(info)
	s.keepInfo(header.Hash, txID, info)
	return info, nil
}

// An info from another block at the read block's height: the block is read again.
var ErrAnotherFork = errors.New("the node answers from another fork")

// java-tron stamps an info with its block's time, which two blocks of one height never share.
func stampedElsewhere(info *core.TransactionInfo, header scan.BlockHeader) bool {
	return info.GetBlockTimeStamp() != 0 && info.GetBlockTimeStamp() != header.BlockTime.UnixMilli()
}

// Nothing reads a call's return data or message, or an internal call that moves no TRX, and an outsider's contract
// makes them megabytes for little energy. An emptied call keeps the index of each after it.
func trim(info *core.TransactionInfo) {
	info.ContractResult, info.ResMessage = nil, nil
	for index, internal := range info.InternalTransactions {
		if internal != nil && (internal.Rejected || !slices.ContainsFunc(internal.CallValueInfo, movesTRX)) {
			info.InternalTransactions[index] = nil
		}
	}
}

func movesTRX(value *core.InternalTransaction_CallValueInfo) bool {
	return value != nil && value.TokenId == "" && value.CallValue != 0
}

// By block hash: a block of another fork at the same height holds its own. A hit keeps the block: a cut read that
// starts in it again keeps every info it paid for.
func (s *RPCSource) keptInfo(blockHash, txID string) *core.TransactionInfo {
	s.infosMu.Lock()
	kept := s.infos[blockHash]
	wire, ok := kept.byTxID[txID]
	if ok {
		kept.at = s.clock()
		s.infos[blockHash] = kept
	}
	s.infosMu.Unlock()
	info := &core.TransactionInfo{}
	if !ok || proto.Unmarshal(wire, info) != nil {
		return nil
	}
	return info
}

func (s *RPCSource) keepInfo(blockHash, txID string, info *core.TransactionInfo) {
	wire, err := proto.Marshal(info)
	if err != nil {
		return
	}
	s.infosMu.Lock()
	defer s.infosMu.Unlock()
	now, held := s.clock(), 0
	for stale, kept := range s.infos {
		if now.Sub(kept.at) >= infosKeptFor {
			delete(s.infos, stale)
		} else {
			held += kept.bytes
		}
	}
	// Past the cap an info is read again rather than held.
	if held+len(wire) > infosKeptBytes {
		return
	}
	kept := s.infos[blockHash]
	if kept.byTxID == nil {
		kept.byTxID = map[string][]byte{}
	}
	kept.bytes += len(wire) - len(kept.byTxID[txID])
	kept.byTxID[txID], kept.at = wire, now
	s.infos[blockHash] = kept
}

func logNamesWatched(logs []jsonrpc.Log, watched Watched) bool {
	for _, log := range logs {
		for _, topic := range log.Topics[min(1, len(log.Topics)):] {
			if address, err := AddressFromTopic(topic); err == nil {
				if _, ok := watched.Addresses[address]; ok {
					return true
				}
			}
		}
	}
	return false
}

func logsAListedTransfer(info *core.TransactionInfo, contracts []string) bool {
	for _, log := range info.GetLog() {
		if len(log.GetTopics()) == 0 || "0x"+hex.EncodeToString(log.GetTopics()[0]) != TRC20TransferTopic {
			continue
		}
		if address, err := NormalizeAddress(hex.EncodeToString(log.GetAddress())); err == nil &&
			slices.Contains(contracts, address) {
			return true
		}
	}
	return false
}

// A base58check contract as java-tron's JSON-RPC names a log's emitter: 20 bytes, 0x-prefixed.
func logWord(contract string) (string, error) {
	parsed, err := tronaddress.NewTronAddressFromBase58(strings.TrimSpace(contract))
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(parsed.Bytes()[1:]), nil
}

func derefAddress(address *string) string {
	if address == nil {
		return ""
	}
	return *address
}
