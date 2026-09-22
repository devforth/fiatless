package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"

	"github.com/shopspring/decimal"
)

// Block returns raw JSON: amounts must never pass through float64.
type RPC interface {
	BlockCount(context.Context) (uint64, error)
	BlockHash(context.Context, uint64) (string, error)
	Block(ctx context.Context, hash string, verbosity int) (json.RawMessage, error)
}

// Core omits prevout silently without undo data; needs Core >= 25, unpruned past the scan range.
var ErrPrevoutUnavailable = errors.New("Bitcoin node did not return input prevouts")

const blockVerbosity = 3

const headerVerbosity = 1

type RPCSource struct {
	rpc   RPC
	clock func() time.Time
}

type RPCSourceConfig struct {
	Clock func() time.Time
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Bitcoin RPC is required")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &RPCSource{rpc: rpc, clock: clock}, nil
}

var _ scan.Source[Observation] = (*RPCSource)(nil)

func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	position, err := s.rpc.BlockCount(ctx)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read Bitcoin block count: %w", err)
	}
	nodeHash, err := s.blockHash(ctx, position)
	if err != nil {
		return scan.Heads{}, err
	}
	hash, err := normalizeHash("head block hash", nodeHash)
	if err != nil {
		return scan.Heads{}, err
	}
	return scan.Heads{
		Observed:   scan.Head{Position: position, Hash: hash},
		ObservedAt: s.clock().UTC(),
	}, nil
}

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	nodeHash, err := s.blockHash(ctx, position)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	raw, err := s.rpc.Block(ctx, nodeHash, headerVerbosity)
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("read Bitcoin block %d header: %w", position, err)
	}
	var header rpcHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		return scan.BlockHeader{}, fmt.Errorf("decode Bitcoin block %d header: %w", position, err)
	}
	return headerOf(position, header)
}

// All or nothing: an unresolved input is a debit the ledger would never see.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
) (scan.BlockEnvelope[Observation], error) {
	nodeHash, err := s.blockHash(ctx, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	raw, err := s.rpc.Block(ctx, nodeHash, blockVerbosity)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
			"read Bitcoin block %d: %w", position, err)
	}
	var block rpcBlock
	if err := json.Unmarshal(raw, &block); err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
			"decode Bitcoin block %d: %w", position, err)
	}
	header, err := headerOf(position, block.rpcHeader)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	if len(block.Tx) == 0 {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
			"Bitcoin block %d returned no transactions", position)
	}

	envelope := scan.BlockEnvelope[Observation]{
		Position: header.Position, Hash: header.Hash,
		ParentHash: header.ParentHash, BlockTime: header.BlockTime,
		Observations: make([]Observation, 0, len(block.Tx)),
	}
	for index, transaction := range block.Tx {
		observation, err := observationOf(header, uint64(index), transaction)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, err
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

func (s *RPCSource) blockHash(ctx context.Context, position uint64) (string, error) {
	if position > math.MaxInt64 {
		return "", fmt.Errorf("Bitcoin block position %d exceeds the node range", position)
	}
	// Bare hex goes back out on the wire: getblock rejects a 0x prefix.
	hash, err := s.rpc.BlockHash(ctx, position)
	if err != nil {
		return "", fmt.Errorf("read Bitcoin block hash at %d: %w", position, err)
	}
	if strings.TrimSpace(hash) == "" {
		return "", fmt.Errorf("Bitcoin node returned no block hash at %d", position)
	}
	return hash, nil
}

// Pointers: a missing field must not decode as block 0 at the epoch.
type rpcHeader struct {
	Hash              string  `json:"hash"`
	Height            *uint64 `json:"height"`
	Time              *int64  `json:"time"`
	PreviousBlockHash string  `json:"previousblockhash"`
}

type rpcBlock struct {
	rpcHeader
	Tx []rpcTransaction `json:"tx"`
}

type rpcTransaction struct {
	TxID string    `json:"txid"`
	Vin  []rpcVin  `json:"vin"`
	Vout []rpcVout `json:"vout"`
}

type rpcVin struct {
	Coinbase string      `json:"coinbase"`
	TxID     string      `json:"txid"`
	Vout     *uint32     `json:"vout"`
	Prevout  *rpcPrevout `json:"prevout"`
}

type rpcPrevout struct {
	Value        *decimal.Decimal `json:"value"`
	ScriptPubKey rpcScriptPubKey  `json:"scriptPubKey"`
}

type rpcVout struct {
	Value        *decimal.Decimal `json:"value"`
	N            *uint32          `json:"n"`
	ScriptPubKey rpcScriptPubKey  `json:"scriptPubKey"`
}

type rpcScriptPubKey struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	Hex     string `json:"hex"`
}

func headerOf(position uint64, header rpcHeader) (scan.BlockHeader, error) {
	hash, err := normalizeHash("block hash", header.Hash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	// Genesis carries no previousblockhash, so block 0 is refused outright.
	parentHash, err := normalizeHash("block parent hash", header.PreviousBlockHash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	if header.Height == nil {
		return scan.BlockHeader{}, fmt.Errorf("Bitcoin block %s reports no height", hash)
	}
	if *header.Height != position {
		return scan.BlockHeader{}, fmt.Errorf(
			"Bitcoin node returned block %d for position %d", *header.Height, position)
	}
	if header.Time == nil {
		return scan.BlockHeader{}, fmt.Errorf("Bitcoin block %d reports no time", position)
	}
	return scan.BlockHeader{
		Position: position, Hash: hash, ParentHash: parentHash,
		BlockTime: time.Unix(*header.Time, 0).UTC(),
	}, nil
}

func observationOf(
	header scan.BlockHeader,
	index uint64,
	transaction rpcTransaction,
) (Observation, error) {
	txID, err := normalizeHash("transaction id", transaction.TxID)
	if err != nil {
		return Observation{}, fmt.Errorf("Bitcoin block %d transaction %d: %w",
			header.Position, index, err)
	}

	isCoinbase := len(transaction.Vin) > 0 && transaction.Vin[0].Coinbase != ""
	// Coinbase suppresses input effects and fee, so position and shape are cross-checked.
	if isCoinbase != (index == 0) {
		return Observation{}, fmt.Errorf(
			"Bitcoin block %d transaction %d has coinbase=%t at that position",
			header.Position, index, isCoinbase)
	}

	observation := Observation{
		TxID: txID, TransactionIndex: index,
		BlockHash: header.Hash, BlockNumber: header.Position,
		BlockTime: header.BlockTime, IsCoinbase: isCoinbase,
		Outputs: make([]Output, 0, len(transaction.Vout)),
	}

	if isCoinbase {
		if len(transaction.Vin) != 1 {
			return Observation{}, fmt.Errorf(
				"Bitcoin block %d coinbase has %d inputs, want 1",
				header.Position, len(transaction.Vin))
		}
	} else {
		observation.Inputs = make([]Input, 0, len(transaction.Vin))
		for position, vin := range transaction.Vin {
			input, err := inputOf(vin)
			if err != nil {
				return Observation{}, fmt.Errorf("Bitcoin transaction %s input %d: %w",
					txID, position, err)
			}
			observation.Inputs = append(observation.Inputs, input)
		}
	}

	for position, vout := range transaction.Vout {
		// n is part of the effect key; the array position would misattribute a truncated response.
		if vout.N == nil || uint64(*vout.N) != uint64(position) {
			return Observation{}, fmt.Errorf(
				"Bitcoin transaction %s output %d reports index %v", txID, position, vout.N)
		}
		if vout.Value == nil {
			return Observation{}, fmt.Errorf(
				"Bitcoin transaction %s output %d reports no value", txID, position)
		}
		value, err := satoshisOf(*vout.Value)
		if err != nil {
			return Observation{}, fmt.Errorf("Bitcoin transaction %s output %d: %w",
				txID, position, err)
		}
		observation.Outputs = append(observation.Outputs, Output{
			Index:    *vout.N,
			Address:  vout.ScriptPubKey.Address,
			ValueSat: value,
		})
	}
	return observation, nil
}

func inputOf(vin rpcVin) (Input, error) {
	if vin.Coinbase != "" {
		return Input{}, errors.New("carries a coinbase script outside the block's first transaction")
	}
	if vin.Prevout == nil {
		return Input{}, ErrPrevoutUnavailable
	}
	if vin.Vout == nil {
		return Input{}, errors.New("names no previous output index")
	}
	if vin.Prevout.Value == nil {
		return Input{}, fmt.Errorf("%w: prevout carries no value", ErrPrevoutUnavailable)
	}
	value, err := satoshisOf(*vin.Prevout.Value)
	if err != nil {
		return Input{}, err
	}
	return Input{
		PrevTxID: vin.TxID,
		PrevVout: *vin.Vout,
		// Empty for bare multisig and non-standard scripts; mainnet has such spends, so never an error.
		Address:  vin.Prevout.ScriptPubKey.Address,
		ValueSat: value,
	}, nil
}

func satoshisOf(value decimal.Decimal) (int64, error) {
	satoshis := value.Shift(bitcoinDecimals)
	if !satoshis.IsInteger() {
		return 0, fmt.Errorf("value %s BTC is not a whole number of satoshis", value.String())
	}
	if satoshis.IsNegative() {
		return 0, fmt.Errorf("value %s BTC is negative", value.String())
	}
	// Bounded before IntPart, which silently truncates a value wider than int64.
	if satoshis.GreaterThan(decimal.NewFromInt(maxMoneySat)) {
		return 0, fmt.Errorf("value %s BTC exceeds the total supply", value.String())
	}
	return satoshis.IntPart(), nil
}
