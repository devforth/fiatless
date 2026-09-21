package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"
	"fiatless/pkg/chainhash"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// RPC is the node-only subset the canonical Tron scanner uses.
type RPC interface {
	GetNowBlock(context.Context) (*api.BlockExtention, error)
	GetBlockByNum(context.Context, int64) (*api.BlockExtention, error)
	GetTransactionInfoByBlockNum(context.Context, int64) ([]*core.TransactionInfo, error)
}

// RPCSource converts authoritative node blocks into the pure decoder's
// source-neutral observations. It never calls an explorer or indexer.
type RPCSource struct {
	rpc   RPC
	clock func() time.Time
}

type RPCSourceConfig struct {
	Clock func() time.Time
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Tron RPC is required")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &RPCSource{rpc: rpc, clock: clock}, nil
}

// Heads reports the node's current head. Tron exposes no safe/finalized tags,
// so only Observed is populated.
func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	block, err := s.rpc.GetNowBlock(ctx)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read Tron head: %w", err)
	}
	head, err := headOf(block)
	if err != nil {
		return scan.Heads{}, err
	}
	return scan.Heads{Observed: head, ObservedAt: s.clock().UTC()}, nil
}

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(block)
}

// Block returns a complete observation set or fails; a transaction with no
// info entry would otherwise commit with a zero fee.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
) (scan.BlockEnvelope[Observation], error) {
	block, err := s.blockAt(ctx, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	header, err := blockHeaderOf(block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}

	infos, err := s.rpc.GetTransactionInfoByBlockNum(ctx, int64(position))
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
			"read Tron transaction info for block %d: %w", position, err)
	}
	byTxID := make(map[string]*core.TransactionInfo, len(infos))
	for _, info := range infos {
		if info == nil || len(info.Id) == 0 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Tron block %d returned a transaction info without an id", position)
		}
		byTxID[hex.EncodeToString(info.Id)] = info
	}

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
		observation, include, err := observationOf(header, uint64(index), transaction, byTxID)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, err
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
		return nil, fmt.Errorf("read Tron block %d: %w", position, err)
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
	// Bare lowercase hex, which is how Tron's own API and Tronscan spell a
	// hash; pkg/chainhash owns the rule and the database CHECK is built from
	// the same one.
	blockHash, err := chainhash.Block(chainhash.Tron, hex.EncodeToString(block.Blockid))
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("Tron block id: %w", err)
	}
	// ParentBlock, not Block: block 0 names an all-zero predecessor, which is
	// the one position where zeros are a value rather than a node saying
	// "no such block".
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

// observationOf returns (observation, include, error). A transaction that
// charges nothing and emits no logs under an unmodelled contract type is
// reported with include=false; anything that costs money is attributed or
// refused.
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
			"Tron block %d transaction %s has no transaction info", header.Position, txID)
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
		if err := proto.Unmarshal(contract.Parameter.GetValue(), &transfer); err != nil {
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
		if err := proto.Unmarshal(contract.Parameter.GetValue(), &trigger); err != nil {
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
		// call_value is TRX sent along with the call -- the caller's spendable
		// balance drops by it exactly as for a transfer, with the contract as
		// recipient. Unread until 2026-09-14: a 100 TRX payable call on Nile was
		// recorded as its fee alone.
		if trigger.CallValue < 0 {
			return Observation{}, false, fmt.Errorf(
				"Tron trigger %s reports a negative call value", txID)
		}
		observation.From = from
		observation.To = &target
		observation.ValueSun = strconv.FormatInt(trigger.CallValue, 10)

	case core.Transaction_Contract_FreezeBalanceContract,
		core.Transaction_Contract_UnfreezeBalanceContract,
		core.Transaction_Contract_WithdrawBalanceContract,
		core.Transaction_Contract_FreezeBalanceV2Contract,
		core.Transaction_Contract_UnfreezeBalanceV2Contract,
		core.Transaction_Contract_WithdrawExpireUnfreezeContract,
		core.Transaction_Contract_CancelAllUnfreezeV2Contract:
		// The staking system moves SPENDABLE TRX without a TransferContract,
		// and until 2026-09-14 these fell to the default arm below: owner and
		// fee only, amount never read. A freeze costs nothing when paid with
		// bandwidth, so the observation carried no effect at all and the
		// tracked-address writer stored nothing -- the ledger drifted from the
		// chain by exactly the frozen amount (163 TRX on one Nile address).
		//
		// Two failure modes, kept apart on purpose: an owner that cannot be
		// read gets the long-tail drop-or-error rule below, but a malformed
		// AMOUNT is never droppable -- the first version routed both through
		// unattributable() and silently dropped a negative freeze because it
		// cost no fee.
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
		// Every other contract type still burns bandwidth or energy, so the fee
		// must be attributed to somebody; a fee whose payer cannot be read is
		// refused rather than posted to nobody.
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

	// The callee's internal transactions, TRX legs only. A revert rolls every
	// one of them back, so a failed call surfaces none: the decoder treats a
	// leg on a failed transaction as a source bug, not a transaction.
	if observation.Succeeded && contract.Type == core.Transaction_Contract_TriggerSmartContract {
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

// ownerAddressOf reads owner_address from the contract body BY NAME, so the
// payer of an unmodelled contract type is attributable without a case per
// type. Never by field number: TransferAssetContract puts asset_name first,
// and an asset name of the right length would parse as an address. The
// message is resolved from the contract's type enum, which is always
// populated, not from the Any's type_url.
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
	if err := proto.Unmarshal(contract.Parameter.GetValue(), message); err != nil {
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

// unattributable applies the long-tail rule to a contract whose owner cannot be
// read: dropped when it cost nothing and moved nothing the ledger tracks,
// refused otherwise, because a fee posted to nobody leaves the ledger short
// with no account to explain it.
func unattributable(txID string, info *core.TransactionInfo, cause error) (Observation, bool, error) {
	if info.Fee == 0 && len(info.Log) == 0 {
		return Observation{}, false, nil
	}
	return Observation{}, false, fmt.Errorf(
		"Tron transaction %s charges a fee with no readable payer: %w", txID, cause)
}

// stakeAmountsOf reads what one staking transaction did to the owner's
// SPENDABLE balance, in SUN, from where Tron actually keeps it -- which is not
// the same place twice. A freeze names its amount in the contract the owner
// signed. Everything the system hands BACK is known only after execution -- an
// expired unfreeze, a v1 unfreeze, a reward claim -- and is reported in the
// transaction info. A V2 unfreeze moves TRX from staked to UNLOCKING, which is
// still not spendable, so it moves nothing here; the spendable credit is the
// WithdrawExpireUnfreeze the owner sends after the lock period.
// CancelAllUnfreezeV2 re-stakes what was unlocking (not spendable either way)
// and withdraws whatever had already expired. At most one of the two results is
// non-zero.
func stakeAmountsOf(
	contract *core.Transaction_Contract, info *core.TransactionInfo,
) (staked, released int64, err error) {
	switch contract.Type {
	case core.Transaction_Contract_FreezeBalanceContract:
		var freeze core.FreezeBalanceContract
		if err := proto.Unmarshal(contract.Parameter.GetValue(), &freeze); err != nil {
			return 0, 0, fmt.Errorf("decode freeze contract: %w", err)
		}
		staked = freeze.FrozenBalance
	case core.Transaction_Contract_FreezeBalanceV2Contract:
		var freeze core.FreezeBalanceV2Contract
		if err := proto.Unmarshal(contract.Parameter.GetValue(), &freeze); err != nil {
			return 0, 0, fmt.Errorf("decode freeze v2 contract: %w", err)
		}
		staked = freeze.FrozenBalance
	case core.Transaction_Contract_UnfreezeBalanceContract:
		released = info.UnfreezeAmount
	case core.Transaction_Contract_WithdrawExpireUnfreezeContract,
		core.Transaction_Contract_CancelAllUnfreezeV2Contract:
		released = info.WithdrawExpireAmount
	case core.Transaction_Contract_WithdrawBalanceContract:
		released = info.WithdrawAmount
	case core.Transaction_Contract_UnfreezeBalanceV2Contract:
		// staked -> unlocking: nothing spendable moves.
	}
	if staked < 0 || released < 0 {
		return 0, 0, fmt.Errorf("%s reports a negative stake amount", contract.Type.String())
	}
	return staked, released, nil
}

// internalNoteMovesSpendableTRX classifies an internal transaction by the note
// the TVM wrote on it (java-tron, Program.java). Only a call, a create and a
// suicide move spendable TRX from the caller to another account. Every stake
// and resource note names TRX that is frozen, unlocking, voted or delegated:
// on Nile, tx de6562e663c3... carried a 1 TRX "delegateResourceOfEnergy" leg to
// the treasury and tx 5d3ce627574b... its "unDelegateResourceOfEnergy" twin,
// and crediting them put the ledger exactly 2 TRX above the chain, which holds
// the same 2063.913539 either way -- delegation changes what an account may
// USE, never what it can spend. The second return says whether the note is in
// the vocabulary at all: a valued leg under a note outside it is a new
// operation whose balance effect is unknown, and guessing either way corrupts
// a balance silently, so the caller refuses the block instead.
// selfStakingNotes are notes this decoder accepts ONLY as a transfer from an
// account to itself.
//
// `withdrawExpireUnfreezeWhileUnfreezing` froze the Nile chain on 2026-09-18
// (transaction 56469be1…dd49c): a contract withdrawing its own expired
// unfreeze while a second unfreeze was still running. Three facts from that
// transaction's info, read off the node rather than assumed:
//
//   - caller_address == transferTo_address == contract_address, so the leg
//     records no movement BETWEEN accounts;
//   - the info carries no top-level amount field at all, so unlike the direct
//     `withdrawExpireUnfreeze` there is nothing stakeAmountsOf would credit
//     and nothing to double count;
//   - the address was a third party's, not one of ours — the chain was frozen
//     over a stranger's staking bookkeeping.
//
// Kept apart from the vocabulary above, and checked against the addresses at
// the call site, for the reason the original refusal exists: if this note ever
// arrives moving value between two DIFFERENT accounts, that is an
// inter-account movement nobody here has seen and the block is still refused.
// Adding it to the plain list would have turned the fix into a licence to drop
// exactly that.
//
// RESIDUAL GAP, stated rather than hidden: an internal staking operation that
// makes TRX spendable inside a contract call has no path to a ledger credit —
// stakeAmountsOf is keyed on the OUTER contract type, which here is a
// TriggerSmartContract. That cannot reach our wallets, which are plain
// accounts derived from a mnemonic and cannot execute contract code, so they
// stake only through the direct contracts stakeAmountsOf already reads.
var selfStakingNotes = map[string]bool{
	"withdrawExpireUnfreezeWhileUnfreezing": true,
}

func internalNoteMovesSpendableTRX(note string) (moves bool, known bool) {
	switch note {
	case "call", "create", "suicide":
		return true, true
	case "withdrawExpireUnfreeze", "cancelAllUnfreezeV2", "voteWitness", "withdrawReward":
		return false, true
	}
	for _, prefix := range []string{
		"freezeFor", "unfreezeFor", "freezeBalanceV2For", "unfreezeBalanceV2For",
		"delegateResourceOf", "unDelegateResourceOf",
	} {
		if strings.HasPrefix(note, prefix) {
			return false, true
		}
	}
	return false, false
}

// internalTransfersOf reads the TRX legs of a call's internal transactions. Each
// leg keeps its POSITION in the info list as its index, so a token or rejected
// leg skipped beside it does not shift the key of one that is kept. A leg's
// value list can carry several entries; the TRX ones (tokenId "" on the wire --
// "trx should be empty", Tron.proto) are summed, every other id is a TRC-10
// token the ledger does not model. A rejected leg was rolled back and moves
// nothing. Negative values are refused: a credit for money nobody had.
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
		// Accepted only in the shape it was observed in: an account paying
		// itself. The same note between two accounts stays unclassified.
		if !known && selfStakingNotes[note] && from == to {
			continue
		}
		if !known {
			return nil, fmt.Errorf(
				"internal transaction %d carries %d SUN under a note %q this decoder cannot classify",
				index, sun, note)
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

// transactionSucceeded requires agreement from the transaction's own result,
// its info record and, for a contract call, its receipt: Tron marks the
// transaction SUCCESS while the contract reverted.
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
