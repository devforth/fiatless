package evm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// RPC is the node-only subset used by the canonical EVM scanner. Public
// indexers deliberately cannot implement this interface: they are bounded
// historical sources, never the live chain authority.
type RPC interface {
	BlockNumber(context.Context) (uint64, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	BlockByNumber(context.Context, *big.Int) (*types.Block, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
}

type RPCSourceConfig struct {
	ChainID             *big.Int
	RequireSafeTag      bool
	RequireFinalizedTag bool
	Clock               func() time.Time
}

// RPCSource converts authoritative node blocks and receipts into the pure
// decoder's source-neutral observations. It never calls an explorer/indexer.
type RPCSource struct {
	rpc                 RPC
	chainID             *big.Int
	requireSafeTag      bool
	requireFinalizedTag bool
	clock               func() time.Time
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("EVM RPC is required")
	}
	if config.ChainID == nil || config.ChainID.Sign() <= 0 {
		return nil, errors.New("positive EVM chain ID is required")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &RPCSource{
		rpc:                 rpc,
		chainID:             new(big.Int).Set(config.ChainID),
		requireSafeTag:      config.RequireSafeTag,
		requireFinalizedTag: config.RequireFinalizedTag,
		clock:               clock,
	}, nil
}

func (s *RPCSource) Heads(ctx context.Context) (Heads, error) {
	position, err := s.rpc.BlockNumber(ctx)
	if err != nil {
		return Heads{}, fmt.Errorf("read observed EVM head: %w", err)
	}
	observedHeader, err := s.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return Heads{}, fmt.Errorf("read observed EVM header %d: %w", position, err)
	}
	observed, err := checkedHeaderHead("observed", position, observedHeader)
	if err != nil {
		return Heads{}, err
	}

	heads := Heads{Observed: observed, ObservedAt: s.clock().UTC()}
	heads.Safe, err = s.optionalTaggedHead(ctx, "safe", big.NewInt(int64(gethrpc.SafeBlockNumber)), s.requireSafeTag)
	if err != nil {
		return Heads{}, err
	}
	heads.Finalized, err = s.optionalTaggedHead(ctx, "finalized", big.NewInt(int64(gethrpc.FinalizedBlockNumber)), s.requireFinalizedTag)
	if err != nil {
		return Heads{}, err
	}
	if heads.Safe != nil && heads.Safe.Position > heads.Observed.Position {
		return Heads{}, errors.New("safe EVM head is ahead of observed head")
	}
	if heads.Finalized != nil && heads.Finalized.Position > heads.Observed.Position {
		return Heads{}, errors.New("finalized EVM head is ahead of observed head")
	}
	if heads.Safe != nil && heads.Finalized != nil && heads.Finalized.Position > heads.Safe.Position {
		return Heads{}, errors.New("finalized EVM head is ahead of safe head")
	}
	return heads, nil
}

func (s *RPCSource) optionalTaggedHead(ctx context.Context, name string, tag *big.Int, required bool) (*Head, error) {
	header, err := s.rpc.HeaderByNumber(ctx, tag)
	if err != nil {
		if !required {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s EVM head: %w", name, err)
	}
	if header == nil {
		if !required {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s EVM head: empty response", name)
	}
	if header.Number == nil || !header.Number.IsUint64() {
		return nil, fmt.Errorf("read %s EVM head: invalid position", name)
	}
	head, err := checkedHeaderHead(name, header.Number.Uint64(), header)
	if err != nil {
		return nil, err
	}
	return &head, nil
}

func checkedHeaderHead(name string, expected uint64, header *types.Header) (Head, error) {
	if header == nil || header.Number == nil || !header.Number.IsUint64() {
		return Head{}, fmt.Errorf("read %s EVM head: invalid header", name)
	}
	if header.Number.Uint64() != expected {
		return Head{}, fmt.Errorf("read %s EVM head: position %d differs from requested %d", name, header.Number.Uint64(), expected)
	}
	hash := header.Hash()
	if hash == (common.Hash{}) {
		return Head{}, fmt.Errorf("read %s EVM head: zero block hash", name)
	}
	return Head{Position: expected, Hash: canonicalHash(hash)}, nil
}

// Header returns an authoritative node header without fetching the block body
// or any transaction receipts.
func (s *RPCSource) Header(ctx context.Context, position uint64) (BlockHeader, error) {
	if position > math.MaxInt64 {
		return BlockHeader{}, errors.New("EVM block position exceeds persistence range")
	}
	header, err := s.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	head, err := checkedHeaderHead("block", position, header)
	if err != nil {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	if position > 0 && header.ParentHash == (common.Hash{}) {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: zero parent hash", position)
	}
	if header.Time > math.MaxInt64 {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: timestamp exceeds persistence range", position)
	}
	return BlockHeader{
		Position: position, Hash: head.Hash,
		ParentHash: canonicalHash(header.ParentHash),
		BlockTime:  time.Unix(int64(header.Time), 0).UTC(),
	}, nil
}

func (s *RPCSource) Block(ctx context.Context, position uint64) (BlockEnvelope, error) {
	if position > math.MaxInt64 {
		return BlockEnvelope{}, errors.New("EVM block position exceeds persistence range")
	}
	block, err := s.rpc.BlockByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: %w", position, err)
	}
	if block == nil || block.Number() == nil || !block.Number().IsUint64() {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: invalid response", position)
	}
	if block.NumberU64() != position {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: node returned position %d", position, block.NumberU64())
	}
	if block.Hash() == (common.Hash{}) {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: zero hash", position)
	}
	if position > 0 && block.ParentHash() == (common.Hash{}) {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: zero parent hash", position)
	}
	if block.Time() > math.MaxInt64 {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: timestamp exceeds persistence range", position)
	}

	envelope := BlockEnvelope{
		Position:     position,
		Hash:         canonicalHash(block.Hash()),
		ParentHash:   canonicalHash(block.ParentHash()),
		BlockTime:    time.Unix(int64(block.Time()), 0).UTC(),
		Observations: make([]Observation, 0, len(block.Transactions())),
	}
	for index, transaction := range block.Transactions() {
		observation, observationErr := s.transactionObservation(ctx, block, uint64(index), transaction)
		if observationErr != nil {
			return BlockEnvelope{}, fmt.Errorf("EVM block %d transaction %d: %w", position, index, observationErr)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

func (s *RPCSource) transactionObservation(ctx context.Context, block *types.Block, index uint64, transaction *types.Transaction) (Observation, error) {
	if transaction == nil {
		return Observation{}, errors.New("nil transaction")
	}
	if transaction.Protected() && transaction.ChainId().Cmp(s.chainID) != 0 {
		return Observation{}, fmt.Errorf("transaction chain ID %s differs from configured %s", transaction.ChainId(), s.chainID)
	}
	sender, err := types.Sender(types.LatestSignerForChainID(s.chainID), transaction)
	if err != nil {
		return Observation{}, fmt.Errorf("recover sender: %w", err)
	}
	receipt, err := s.rpc.TransactionReceipt(ctx, transaction.Hash())
	if err != nil {
		return Observation{}, fmt.Errorf("read receipt: %w", err)
	}
	if receipt == nil {
		return Observation{}, errors.New("missing receipt")
	}
	if err := validateReceipt(block, index, transaction, receipt); err != nil {
		return Observation{}, err
	}

	fee, err := completeFeeAtomic(transaction, receipt)
	if err != nil {
		return Observation{}, err
	}
	var recipient *string
	if transaction.To() != nil {
		value := canonicalAddress(*transaction.To())
		recipient = &value
	} else if receipt.Status == types.ReceiptStatusSuccessful && transaction.Value().Sign() > 0 {
		if receipt.ContractAddress == (common.Address{}) {
			return Observation{}, errors.New("successful value-bearing contract creation has no receipt contract address")
		}
		value := canonicalAddress(receipt.ContractAddress)
		recipient = &value
	}

	logs := make([]LogObservation, 0, len(receipt.Logs))
	for logPosition, entry := range receipt.Logs {
		if entry == nil {
			return Observation{}, fmt.Errorf("receipt log %d is nil", logPosition)
		}
		if entry.TxHash != transaction.Hash() || entry.BlockHash != block.Hash() || entry.BlockNumber != block.NumberU64() || uint64(entry.TxIndex) != index {
			return Observation{}, fmt.Errorf("receipt log %d identity differs from parent transaction/block", logPosition)
		}
		topics := make([]string, len(entry.Topics))
		for topicIndex, topic := range entry.Topics {
			topics[topicIndex] = canonicalHash(topic)
		}
		logs = append(logs, LogObservation{
			ContractAddress: canonicalAddress(entry.Address),
			Topics:          topics,
			Data:            hexutil.Encode(entry.Data),
			LogIndex:        uint64(entry.Index),
			Removed:         entry.Removed,
		})
	}

	return Observation{
		TxHash:           canonicalHash(transaction.Hash()),
		BlockHash:        canonicalHash(block.Hash()),
		BlockNumber:      block.NumberU64(),
		TransactionIndex: index,
		From:             canonicalAddress(sender),
		To:               recipient,
		ValueAtomic:      transaction.Value().String(),
		FeeAtomic:        fee.String(),
		Input:            hexutil.Encode(transaction.Data()),
		Succeeded:        receipt.Status == types.ReceiptStatusSuccessful,
		Logs:             logs,
	}, nil
}

func validateReceipt(block *types.Block, index uint64, transaction *types.Transaction, receipt *types.Receipt) error {
	if receipt.Status != types.ReceiptStatusFailed && receipt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("unsupported receipt status %d", receipt.Status)
	}
	if receipt.TxHash != transaction.Hash() {
		return errors.New("receipt transaction hash differs from requested transaction")
	}
	if receipt.BlockHash != block.Hash() || receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(block.Number()) != 0 {
		return errors.New("receipt inclusion block differs from requested block")
	}
	if uint64(receipt.TransactionIndex) != index {
		return fmt.Errorf("receipt transaction index %d differs from block index %d", receipt.TransactionIndex, index)
	}
	if receipt.Status == types.ReceiptStatusFailed && len(receipt.Logs) != 0 {
		return errors.New("failed receipt contains logs")
	}
	return nil
}

func completeFeeAtomic(transaction *types.Transaction, receipt *types.Receipt) (*big.Int, error) {
	price := receipt.EffectiveGasPrice
	if price == nil {
		price = transaction.GasPrice()
	}
	if price == nil || price.Sign() < 0 {
		return nil, errors.New("receipt has no valid effective gas price")
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), price)
	if receipt.BlobGasUsed > 0 {
		if receipt.BlobGasPrice == nil || receipt.BlobGasPrice.Sign() < 0 {
			return nil, errors.New("blob receipt has no valid blob gas price")
		}
		blobFee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.BlobGasUsed), receipt.BlobGasPrice)
		fee.Add(fee, blobFee)
	}
	return fee, nil
}

func canonicalHash(value common.Hash) string {
	return value.Hex()
}

func canonicalAddress(value common.Address) string {
	return strings.ToLower(value.Hex())
}
