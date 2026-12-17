package tron

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/javaproto"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/grpcclient"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

type RPC interface {
	GetNowBlock(context.Context) (*api.BlockExtention, error)
	GetBlockByNum(context.Context, int64) (*api.BlockExtention, error)
	GetTransactionInfoByBlockNum(context.Context, int64) ([]*core.TransactionInfo, error)
}

// The reason a scanner records for a block holding a contract java-tron's parser would refuse.
const ContractUnreadable = "tron_contract_unreadable"

// The scanner's named wait on a node that answers a block past the client's receive limit.
const NodeResponseTooLarge = "tron_node_response_too_large"

// No block finished inside the live scanner's lease: the node is too slow for it, or in cheap mode the plan's credits
// read fewer of its transactions' infos than it holds, and each read goes on past the last.
const NodeSlowerThanLease = "tron_node_slower_than_lease"

// The scanner's named waits on lists the block's header does not carry; only txTrieRoot binds them, and
// its merkle root is not recomputed here.
const (
	// An info for a transaction the block does not list: the body may have lost a landed transaction.
	NodeInfoUnlisted = "tron_node_info_unlisted"
	// [] under a non-zero txTrieRoot, or transactions under the zero one an empty block carries.
	NodeListUnrooted = "tron_node_list_unrooted"
	// A listed transaction with no info at the head: java-tron keeps infos only under storage.transHistory.switch.
	NodeInfosUnkept = "tron_node_infos_unkept"
	// The node's plan refused a block's infos for their cost: the next read is cheap.
	NodePlanLimited = "tron_node_plan_limited"
)

var errInfoMissing = errors.New("has no transaction info")

// A note java-tron may add in a later release; the operator's pass skips it as it does an unreadable body.
var errNoteUnclassified = errors.New("this decoder cannot classify")

func namedIfTooLarge(err error) error {
	if !grpcclient.ResponseTooLarge(err) && !errors.Is(err, javaproto.ErrBodyTooLarge) {
		return err
	}
	return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
		"%w: no Tron block, transaction or transaction info has held that much, so the node or a proxy in front of "+
			"it is likely broken; point TRON_NODE_ADDRESS at another node, and report it if a healthy node answers "+
			"the same", err)}
}

type RPCSource struct {
	rpc            RPC
	clock          func() time.Time
	passUnreadable map[string]string
	cheap          *CheapReads

	// The last heads read, which a cheap read reuses and bounds its ranges by.
	headsMu sync.Mutex
	heads   scan.Heads
	headsAt time.Time

	// One range read at a time; its blocks are served once each.
	rangeMu sync.Mutex
	cacheMu sync.Mutex
	cached  map[uint64]cachedBlock

	// The infos cheap reads got, by block hash: a read never pays twice for one, cut or not.
	infosMu sync.Mutex
	infos   map[string]keptInfos
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Transaction id to block hash: unreadable contracts or notes an operator proved touch no tracked address.
	PassUnreadable map[string]string
	// Nil reads every block in full.
	Cheap *CheapReads
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Tron RPC is required")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	if config.Cheap != nil && (config.Cheap.Cheap == nil || config.Cheap.Ranges == nil || config.Cheap.Watched == nil) {
		return nil, errors.New("Tron cheap reads need the mode, a range reader and the watched set")
	}
	return &RPCSource{rpc: rpc, clock: clock, passUnreadable: config.PassUnreadable, cheap: config.Cheap,
		cached: map[uint64]cachedBlock{}, infos: map[string]keptInfos{}}, nil
}

// ParsePassUnreadable reads "<transaction id>@<block hash>" entries, comma-separated.
func ParsePassUnreadable(value string) (map[string]string, error) {
	passed := map[string]string{}
	position := 0
	for entry := range strings.SplitSeq(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		position++
		txID, blockHash, found := strings.Cut(entry, "@")
		normalizedTx, txErr := chainhash.Transaction(chainhash.Tron, txID)
		normalizedBlock, blockErr := chainhash.Block(chainhash.Tron, blockHash)
		if !found || txErr != nil || blockErr != nil {
			// By position, never quoted: /readyz shows it unauthenticated, and a value pasted by mistake may be a key.
			return nil, fmt.Errorf("entry %d is not <transaction id>@<block hash> (%v): correct it and recreate the "+
				"api with the new environment", position, cmp.Or(txErr, blockErr))
		}
		passed[normalizedTx] = normalizedBlock
	}
	return passed, nil
}

// Cheap mode reads the head once a range: at every 3-second poll it alone would spend a free plan's day.
func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	if s.cheapMode() {
		s.headsMu.Lock()
		heads, at := s.heads, s.headsAt
		s.headsMu.Unlock()
		if !at.IsZero() && s.clock().Sub(at) < CheapHeadsEvery {
			return heads, nil
		}
	}
	block, err := s.rpc.GetNowBlock(ctx)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read Tron head: %w", err)
	}
	head, err := headOf(block)
	if err != nil {
		return scan.Heads{}, err
	}
	now := s.clock()
	heads := scan.Heads{Observed: head, ObservedAt: now.UTC()}
	s.headsMu.Lock()
	s.heads, s.headsAt = heads, now
	s.headsMu.Unlock()
	return heads, nil
}

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(block)
}

// All or nothing: a transaction with no info entry would commit with a zero fee.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
) (scan.BlockEnvelope[Observation], error) {
	return s.block(ctx, position, true)
}

// The history lane's reads: a missing info there may be an old block the node applied with no infos kept, which its
// settings today cannot change, so it is not named as them; the read still refuses it.
func (s *RPCSource) History() HistoryBlocks { return HistoryBlocks{source: s} }

type HistoryBlocks struct{ source *RPCSource }

func (h HistoryBlocks) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[Observation], error) {
	return h.source.block(ctx, position, false)
}

func (s *RPCSource) block(
	ctx context.Context,
	position uint64,
	head bool,
) (scan.BlockEnvelope[Observation], error) {
	if s.cheapMode() {
		return s.cheapBlock(ctx, position, head)
	}
	block, err := s.blockAt(ctx, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	header, err := rootedHeaderOf(block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}

	infos, err := s.rpc.GetTransactionInfoByBlockNum(ctx, int64(position)) //nolint:gosec // G115: blockAt refused one past MaxInt64
	if err != nil {
		if refusal, ok := credits.ParseRefusal(err); ok && refusal.SettlesCheap(credits.BlockInfosCredits) {
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodePlanLimited, Err: fmt.Errorf(
				"the Tron node's plan refused block %d's transaction infos, so Tron reads in cheap mode from the next "+
					"run: %w", position, err)}
		}
		return scan.BlockEnvelope[Observation]{}, namedIfTooLarge(fmt.Errorf(
			"read Tron transaction info for block %d: %w", position, err))
	}
	return s.observeInfos(header, block, infos, head)
}

// A block's observations from all of its infos.
func (s *RPCSource) observeInfos(
	header scan.BlockHeader, block *api.BlockExtention, infos []*core.TransactionInfo, head bool,
) (scan.BlockEnvelope[Observation], error) {
	listed := make(map[string]struct{}, len(block.Transactions))
	for _, transaction := range block.Transactions {
		listed[hex.EncodeToString(transaction.GetTxid())] = struct{}{}
	}
	byTxID := make(map[string]*core.TransactionInfo, len(infos))
	for _, info := range infos {
		if info == nil || len(info.Id) == 0 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Tron block %d returned a transaction info without an id", header.Position)
		}
		id := hex.EncodeToString(info.Id)
		// One way only: java-tron leaves out an info it never stored, never lists one of another block.
		if _, ok := listed[id]; !ok {
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodeInfoUnlisted, Err: fmt.Errorf(
				"Tron block %d %s has an info for transaction %s it does not list: the node or a proxy in front of it "+
					"may have left a landed transaction out of the block; point TRON_NODE_ADDRESS at another node",
				header.Position, header.Hash, id)}
		}
		if stampedElsewhere(info, header) {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf("Tron block %d %s is stamped %d and its info for "+
				"transaction %s %d: the node answers from another fork; the scanner reads the block again",
				header.Position, header.Hash, header.BlockTime.UnixMilli(), id, info.GetBlockTimeStamp())
		}
		byTxID[id] = info
	}
	return s.observe(header, block, byTxID, nil, head)
}

// A header whose transaction list its txTrieRoot can carry: java-tron roots an empty block at zero
// (BlockCapsule.calcMerkleRoot), so any other pairing is not its block.
func rootedHeaderOf(block *api.BlockExtention) (scan.BlockHeader, error) {
	header, err := blockHeaderOf(block)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	rooted := slices.ContainsFunc(block.BlockHeader.RawData.TxTrieRoot, func(b byte) bool { return b != 0 })
	if rooted != (len(block.Transactions) > 0) {
		return scan.BlockHeader{}, &scan.ReadFailure{Reason: NodeListUnrooted, Err: fmt.Errorf(
			"Tron block %d %s lists %d transactions under txTrieRoot %x: the node or a proxy in front of it answered a "+
				"body its header does not carry; point TRON_NODE_ADDRESS at another node",
			header.Position, header.Hash, len(block.Transactions), block.BlockHeader.RawData.TxTrieRoot)}
	}
	return header, nil
}

// One block's observations from its infos; a cheap read names the transactions it read (wanted), nil being all.
func (s *RPCSource) observe(
	header scan.BlockHeader, block *api.BlockExtention, byTxID map[string]*core.TransactionInfo,
	wanted map[string]bool, head bool,
) (scan.BlockEnvelope[Observation], error) {
	position := header.Position
	envelope := scan.BlockEnvelope[Observation]{
		Position: header.Position, Hash: header.Hash,
		ParentHash: header.ParentHash, BlockTime: header.BlockTime,
		Observations: make([]Observation, 0, len(block.Transactions)),
	}
	for index, transaction := range block.Transactions {
		if index > math.MaxInt32 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Tron block %d has an unreasonable transaction count", position)
		}
		if wanted != nil && !wanted[hex.EncodeToString(transaction.GetTxid())] {
			continue
		}
		observation, include, err := observationOf(header, uint64(index), transaction, byTxID)
		if head && errors.Is(err, errInfoMissing) {
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: NodeInfosUnkept, Err: fmt.Errorf(
				"%w: java-tron keeps transaction infos only with storage.transHistory.switch on; turn it on, or point "+
					"TRON_NODE_ADDRESS at a node that keeps them", err)}
		}
		if errors.Is(err, javaproto.ErrRefused) || errors.Is(err, errNoteUnclassified) {
			// Passed only while still unreadable, and only in the block the operator's proof named.
			if s.passUnreadable[hex.EncodeToString(transaction.GetTxid())] == header.Hash {
				continue
			}
			return scan.BlockEnvelope[Observation]{}, &scan.ReadFailure{Reason: ContractUnreadable,
				Err: fmt.Errorf("Tron block %d %s: %w", header.Position, header.Hash, err)}
		}
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, namedIfTooLarge(err)
		}
		if include {
			envelope.Observations = append(envelope.Observations, observation)
		}
	}
	return envelope, nil
}

func (s *RPCSource) blockAt(ctx context.Context, position uint64) (*api.BlockExtention, error) {
	if position > math.MaxInt64 {
		return nil, fmt.Errorf("Tron block position %d exceeds the node range", position)
	}
	block, err := s.rpc.GetBlockByNum(ctx, int64(position))
	if err != nil {
		return nil, namedIfTooLarge(fmt.Errorf("read Tron block %d: %w", position, err))
	}
	if block == nil {
		return nil, fmt.Errorf("Tron block %d is unavailable", position)
	}
	header, err := blockHeaderOf(block)
	if err != nil {
		return nil, err
	}
	if header.Position != position {
		return nil, fmt.Errorf(
			"Tron node returned block %d for position %d", header.Position, position)
	}
	return block, nil
}

func headOf(block *api.BlockExtention) (scan.Head, error) {
	header, err := blockHeaderOf(block)
	if err != nil {
		return scan.Head{}, err
	}
	return scan.Head{Position: header.Position, Hash: header.Hash}, nil
}

func blockHeaderOf(block *api.BlockExtention) (scan.BlockHeader, error) {
	if block == nil || block.BlockHeader == nil || block.BlockHeader.RawData == nil {
		return scan.BlockHeader{}, errors.New("Tron block is missing its header")
	}
	raw := block.BlockHeader.RawData
	if raw.Number < 0 {
		return scan.BlockHeader{}, errors.New("Tron block number is negative")
	}
	if len(block.Blockid) == 0 {
		return scan.BlockHeader{}, errors.New("Tron block is missing its id")
	}
	if len(raw.ParentHash) == 0 {
		return scan.BlockHeader{}, errors.New("Tron block is missing its parent hash")
	}
	// Bare lowercase hex, as Tron spells it; internal/chainhash and the DB CHECK share the rule.
	blockHash, err := chainhash.Block(chainhash.Tron, hex.EncodeToString(block.Blockid))
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("Tron block id: %w", err)
	}
	// ParentBlock, not Block: block 0's all-zero parent is a value, not a missing block.
	parentHash, err := chainhash.ParentBlock(chainhash.Tron, hex.EncodeToString(raw.ParentHash))
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("Tron parent hash: %w", err)
	}
	// Tron timestamps are milliseconds since the epoch.
	return scan.BlockHeader{
		Position:   uint64(raw.Number),
		Hash:       blockHash,
		ParentHash: parentHash,
		BlockTime:  time.UnixMilli(raw.Timestamp).UTC(),
	}, nil
}

// Drops only an unmodelled type that cost and logged nothing; all else is attributed or refused.
func observationOf(
	header scan.BlockHeader,
	index uint64,
	transaction *api.TransactionExtention,
	infos map[string]*core.TransactionInfo,
) (Observation, bool, error) {
	if transaction == nil || transaction.Transaction == nil ||
		transaction.Transaction.RawData == nil ||
		len(transaction.Transaction.RawData.Contract) == 0 {
		return Observation{}, false, fmt.Errorf(
			"Tron block %d transaction %d has no contract", header.Position, index)
	}
	txID := hex.EncodeToString(transaction.Txid)
	info, ok := infos[txID]
	if !ok {
		return Observation{}, false, fmt.Errorf(
			"Tron block %d transaction %s %w", header.Position, txID, errInfoMissing)
	}

	contract := transaction.Transaction.RawData.Contract[0]
	observation := Observation{
		TxHash: txID, BlockHash: header.Hash,
		BlockNumber: header.Position, TransactionIndex: index,
		ContractType: contractTypeName(contract.Type),
		ValueSun:     "0",
		FeeSun:       strconv.FormatInt(info.Fee, 10),
		Succeeded:    transactionSucceeded(transaction.Transaction, info),
	}
	if info.Fee < 0 {
		return Observation{}, false, fmt.Errorf(
			"Tron transaction %s reports a negative fee", txID)
	}

	switch contract.Type {
	case core.Transaction_Contract_TransferContract:
		var transfer core.TransferContract
		if err := javaproto.Unmarshal(contract.Parameter.GetValue(), &transfer); err != nil {
			return Observation{}, false, fmt.Errorf(
				"decode Tron transfer contract %s: %w", txID, err)
		}
		if transfer.Amount < 0 {
			return Observation{}, false, fmt.Errorf(
				"Tron transfer %s reports a negative amount", txID)
		}
		from, err := NormalizeAddress(hex.EncodeToString(transfer.OwnerAddress))
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron transfer %s sender: %w", txID, err)
		}
		to, err := NormalizeAddress(hex.EncodeToString(transfer.ToAddress))
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron transfer %s recipient: %w", txID, err)
		}
		observation.From = from
		observation.To = &to
		observation.ValueSun = strconv.FormatInt(transfer.Amount, 10)

	case core.Transaction_Contract_TriggerSmartContract:
		var trigger core.TriggerSmartContract
		if err := javaproto.Unmarshal(contract.Parameter.GetValue(), &trigger); err != nil {
			return Observation{}, false, fmt.Errorf(
				"decode Tron trigger contract %s: %w", txID, err)
		}
		from, err := NormalizeAddress(hex.EncodeToString(trigger.OwnerAddress))
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron trigger %s sender: %w", txID, err)
		}
		target, err := NormalizeAddress(hex.EncodeToString(trigger.ContractAddress))
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron trigger %s contract: %w", txID, err)
		}
		// call_value leaves the caller's spendable balance like a transfer, with the contract as recipient.
		if trigger.CallValue < 0 {
			return Observation{}, false, fmt.Errorf(
				"Tron trigger %s reports a negative call value", txID)
		}
		observation.From = from
		observation.To = &target
		observation.ValueSun = strconv.FormatInt(trigger.CallValue, 10)

	case core.Transaction_Contract_CreateSmartContract:
		// A deployment is a TVM call too: call_value funds the new contract, its constructor pays onward.
		var create core.CreateSmartContract
		if err := javaproto.Unmarshal(contract.Parameter.GetValue(), &create); err != nil {
			return Observation{}, false, fmt.Errorf(
				"decode Tron create contract %s: %w", txID, err)
		}
		from, err := NormalizeAddress(hex.EncodeToString(create.OwnerAddress))
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron create %s sender: %w", txID, err)
		}
		callValue := create.GetNewContract().GetCallValue()
		if callValue < 0 {
			return Observation{}, false, fmt.Errorf(
				"Tron create %s reports a negative call value", txID)
		}
		observation.From = from
		observation.ValueSun = strconv.FormatInt(callValue, 10)
		// As on EVM, only a funded deploy names its contract: an unfunded one keeps its stored envelope.
		if observation.Succeeded && callValue > 0 && len(info.ContractAddress) > 0 {
			created, err := NormalizeAddress(hex.EncodeToString(info.ContractAddress))
			if err != nil {
				return Observation{}, false, fmt.Errorf("Tron create %s contract: %w", txID, err)
			}
			observation.To = &created
		}

	case core.Transaction_Contract_FreezeBalanceContract,
		core.Transaction_Contract_UnfreezeBalanceContract,
		core.Transaction_Contract_WithdrawBalanceContract,
		core.Transaction_Contract_FreezeBalanceV2Contract,
		core.Transaction_Contract_UnfreezeBalanceV2Contract,
		core.Transaction_Contract_WithdrawExpireUnfreezeContract,
		core.Transaction_Contract_CancelAllUnfreezeV2Contract:
		// An unreadable owner takes the long-tail rule below, but a malformed amount is never droppable.
		owner, err := ownerAddressOf(contract)
		if err != nil {
			return unattributable(txID, info, err)
		}
		staked, released, err := stakeAmountsOf(contract, info)
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron transaction %s: %w", txID, err)
		}
		observation.From = owner
		observation.StakedSun = strconv.FormatInt(staked, 10)
		observation.ReleasedSun = strconv.FormatInt(released, 10)

	default:
		// Every type costs bandwidth or energy; a fee whose payer is unreadable is refused, never unassigned.
		// TRC-10 sales, exchanges and market orders move TRX only for issuers, traders and makers; ours never are.
		owner, err := ownerAddressOf(contract)
		if err != nil {
			return unattributable(txID, info, err)
		}
		observation.From = owner
	}

	logs, err := logObservationsOf(info)
	if err != nil {
		return Observation{}, false, fmt.Errorf("Tron transaction %s logs: %w", txID, err)
	}
	observation.Logs = logs

	// A revert rolls every leg back. Read on every type: the decoder refuses a leg off a TVM call, never drops it.
	if observation.Succeeded {
		legs, err := internalTransfersOf(info)
		if err != nil {
			return Observation{}, false, fmt.Errorf("Tron transaction %s internal transfers: %w", txID, err)
		}
		observation.InternalTransfers = legs
	}
	return observation, true, nil
}

func logObservationsOf(info *core.TransactionInfo) ([]LogObservation, error) {
	logs := make([]LogObservation, 0, len(info.Log))
	for index, log := range info.Log {
		if log == nil {
			return nil, fmt.Errorf("log %d is empty", index)
		}
		topics := make([]string, 0, len(log.Topics))
		for _, topic := range log.Topics {
			topics = append(topics, "0x"+hex.EncodeToString(topic))
		}
		// Log addresses are bare 20-byte TVM words.
		logs = append(logs, LogObservation{
			ContractAddress: "0x" + hex.EncodeToString(log.Address),
			Topics:          topics,
			Data:            "0x" + hex.EncodeToString(log.Data),
			LogIndex:        uint64(index),
		})
	}
	return logs, nil
}

// By field name, never number: TransferAssetContract puts asset_name first. The message type
// comes from the contract's type enum, which is always set, not the Any's type_url.
func ownerAddressOf(contract *core.Transaction_Contract) (string, error) {
	if contract == nil || contract.Parameter == nil {
		return "", errors.New("contract has no parameter")
	}
	name := protoreflect.FullName("protocol." + contract.Type.String())
	messageType, err := protoregistry.GlobalTypes.FindMessageByName(name)
	if err != nil {
		return "", fmt.Errorf("resolve contract type %s: %w", name, err)
	}
	message := messageType.New().Interface()
	if err := javaproto.Unmarshal(contract.Parameter.GetValue(), message); err != nil {
		return "", fmt.Errorf("decode %s body: %w", name, err)
	}
	field := message.ProtoReflect().Descriptor().Fields().ByName("owner_address")
	if field == nil {
		return "", errors.New("contract body has no owner address")
	}
	if field.Kind() != protoreflect.BytesKind {
		return "", fmt.Errorf("owner address field is %s, want bytes", field.Kind())
	}
	return NormalizeAddress(hex.EncodeToString(message.ProtoReflect().Get(field).Bytes()))
}

func unattributable(txID string, info *core.TransactionInfo, cause error) (Observation, bool, error) {
	if info.Fee == 0 && len(info.Log) == 0 {
		return Observation{}, false, nil
	}
	return Observation{}, false, fmt.Errorf(
		"Tron transaction %s charges a fee with no readable payer: %w", txID, cause)
}

// A freeze's amount is in the signed contract; what the system hands back is known only after
// execution, in the info. A V2 unfreeze also withdraws every unstake whose wait has ended.
func stakeAmountsOf(
	contract *core.Transaction_Contract, info *core.TransactionInfo,
) (staked, released int64, err error) {
	switch contract.Type {
	case core.Transaction_Contract_FreezeBalanceContract:
		var freeze core.FreezeBalanceContract
		if err := javaproto.Unmarshal(contract.Parameter.GetValue(), &freeze); err != nil {
			return 0, 0, fmt.Errorf("decode freeze contract: %w", err)
		}
		staked = freeze.FrozenBalance
	case core.Transaction_Contract_FreezeBalanceV2Contract:
		var freeze core.FreezeBalanceV2Contract
		if err := javaproto.Unmarshal(contract.Parameter.GetValue(), &freeze); err != nil {
			return 0, 0, fmt.Errorf("decode freeze v2 contract: %w", err)
		}
		staked = freeze.FrozenBalance
	case core.Transaction_Contract_UnfreezeBalanceContract:
		released = info.UnfreezeAmount
	case core.Transaction_Contract_WithdrawExpireUnfreezeContract,
		core.Transaction_Contract_CancelAllUnfreezeV2Contract,
		core.Transaction_Contract_UnfreezeBalanceV2Contract:
		released = info.WithdrawExpireAmount
	case core.Transaction_Contract_WithdrawBalanceContract:
		released = info.WithdrawAmount
	}
	if staked < 0 || released < 0 {
		return 0, 0, fmt.Errorf("%s reports a negative stake amount", contract.Type.String())
	}
	return staked, released, nil
}

// Notes accepted only on a leg from an account to itself (a contract withdrawing its own
// expired unfreeze); the same note between two accounts still refuses the block.
var selfStakingNotes = map[string]bool{
	"withdrawExpireUnfreezeWhileUnfreezing": true,
	"withdrawExpireUnfreezeWhileCanceling":  true,
}

// Every note java-tron's Program.java writes. Only call, create and suicide move spendable TRX.
// known=false is an unseen note: the caller refuses the block rather than guess a balance.
func internalNoteMovesSpendableTRX(note string) (moves bool, known bool) {
	switch note {
	case "call", "create", "suicide":
		return true, true
	// WhileSuiciding itemises expired unfreezes the suicide leg's value already pays the inheritor.
	case "withdrawExpireUnfreeze", "cancelAllUnfreezeV2", "voteWitness", "withdrawReward",
		"withdrawExpireUnfreezeWhileSuiciding":
		return false, true
	}
	for _, prefix := range []string{
		"freezeFor", "unfreezeFor", "freezeBalanceV2For", "unfreezeBalanceV2For",
		"delegateResourceOf", "unDelegateResourceOf",
	} {
		if resource, ok := strings.CutPrefix(note, prefix); ok && stakingResources[resource] {
			return false, true
		}
	}
	return false, false
}

// Program.convertResourceToString's answers.
var stakingResources = map[string]bool{"Bandwidth": true, "Energy": true, "TronPower": true, "UnknownType": true}

// TRX is tokenId "" on the wire (Tron.proto); other ids are TRC-10 tokens the ledger does not model.
func internalTransfersOf(info *core.TransactionInfo) ([]InternalTransfer, error) {
	var legs []InternalTransfer
	for index, internal := range info.InternalTransactions {
		if internal == nil || internal.Rejected {
			continue
		}
		var sun int64
		for _, value := range internal.CallValueInfo {
			if value == nil || value.TokenId != "" {
				continue
			}
			if value.CallValue < 0 {
				return nil, fmt.Errorf("internal transaction %d reports a negative TRX value", index)
			}
			sun += value.CallValue
		}
		if sun == 0 {
			continue
		}
		from, err := NormalizeAddress(hex.EncodeToString(internal.CallerAddress))
		if err != nil {
			return nil, fmt.Errorf("internal transaction %d caller: %w", index, err)
		}
		to, err := NormalizeAddress(hex.EncodeToString(internal.TransferToAddress))
		if err != nil {
			return nil, fmt.Errorf("internal transaction %d recipient: %w", index, err)
		}
		note := string(internal.Note)
		moves, known := internalNoteMovesSpendableTRX(note)
		// Only as an account paying itself; between two accounts it stays unclassified.
		if !known && selfStakingNotes[note] && from == to {
			continue
		}
		if !known {
			return nil, fmt.Errorf("internal transaction %d carries %d SUN under a note %q %w",
				index, sun, note, errNoteUnclassified)
		}
		if !moves {
			continue
		}
		legs = append(legs, InternalTransfer{
			Index: uint64(index), From: from, To: to, ValueSun: strconv.FormatInt(sun, 10),
		})
	}
	return legs, nil
}

// Tron marks a transaction SUCCESS even when its contract reverted, so the receipt must agree too.
func transactionSucceeded(transaction *core.Transaction, info *core.TransactionInfo) bool {
	if info.Result != core.TransactionInfo_SUCESS {
		return false
	}
	if len(transaction.Ret) == 0 ||
		transaction.Ret[0].ContractRet != core.Transaction_Result_SUCCESS {
		return false
	}
	if info.Receipt != nil && info.Receipt.Result != core.Transaction_Result_DEFAULT &&
		info.Receipt.Result != core.Transaction_Result_SUCCESS {
		return false
	}
	return true
}

func contractTypeName(contractType core.Transaction_Contract_ContractType) string {
	if name, ok := core.Transaction_Contract_ContractType_name[int32(contractType)]; ok {
		return name
	}
	return "UnknownContract"
}
