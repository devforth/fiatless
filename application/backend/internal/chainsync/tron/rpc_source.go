package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"fiatless/internal/chainsync/scan"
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
	// Tron timestamps are milliseconds since the epoch.
	return scan.BlockHeader{
		Position:   uint64(raw.Number),
		Hash:       "0x" + hex.EncodeToString(block.Blockid),
		ParentHash: "0x" + hex.EncodeToString(raw.ParentHash),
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
		TxHash: "0x" + txID, BlockHash: header.Hash,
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
		observation.From = from
		observation.To = &target

	default:
		// Every other contract type still burns bandwidth or energy, so the fee
		// must be attributed to somebody; a fee whose payer cannot be read is
		// refused rather than posted to nobody.
		owner, err := ownerAddressOf(contract)
		if err != nil {
			if info.Fee == 0 && len(info.Log) == 0 {
				return Observation{}, false, nil
			}
			return Observation{}, false, fmt.Errorf(
				"Tron transaction %s charges a fee with no readable payer: %w", txID, err)
		}
		observation.From = owner
	}

	logs, err := logObservationsOf(info)
	if err != nil {
		return Observation{}, false, fmt.Errorf("Tron transaction %s logs: %w", txID, err)
	}
	observation.Logs = logs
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
