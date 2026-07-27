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

// RPC is the node-only subset the canonical Bitcoin scanner uses.
//
// Block returns the raw JSON result rather than a decoded map because the
// monetary fields must never pass through float64 — see satoshisOf. A client
// that hands back map[string]interface{} has already lost satoshis by the time
// this package sees the block, which is why the existing
// pkg/blockchains/bitcoin/client helpers are deliberately not reused here.
//
// An address-index explorer cannot implement this: it has no block contents and
// no continuously verified head.
type RPC interface {
	BlockCount(context.Context) (uint64, error)
	BlockHash(context.Context, uint64) (string, error)
	Block(ctx context.Context, hash string, verbosity int) (json.RawMessage, error)
}

// ErrPrevoutUnavailable means the node answered `getblock … 3` without the
// per-input `prevout` object.
//
// It is a distinct sentinel because it is an OPERATIONAL fault with one fix —
// run Bitcoin Core >= 25.0, unpruned past the scan range — and it must not be
// mistaken for a malformed block. Core omits prevout silently when block undo
// data is missing, so without this check the scanner would see every input as
// addressless and value-less: every debit dropped and every fee wrong.
var ErrPrevoutUnavailable = errors.New("Bitcoin node did not return input prevouts")

// blockVerbosity is 3, not 2, because an input names only the outpoint it
// spends. The address and value being spent live in the PREVIOUS block, and a
// pure decoder cannot go fetch them. Verbosity 3 inlines them (Core >= 25.0);
// the alternative — getrawtransaction per input — needs -txindex and multiplies
// RPC calls by input count.
const blockVerbosity = 3

// headerVerbosity is 1: hash, height, time and previousblockhash with only the
// txid list, which the ancestry walk and checkpoint provisioning never read.
const headerVerbosity = 1

// RPCSource converts authoritative node blocks into the pure decoder's
// observations. It never calls an explorer or indexer.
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

// Heads reports the node's current tip.
//
// Bitcoin has no safe or finalized tag — confirmation depth is the only
// finality it offers — so Safe and Finalized stay nil and the scanner anchors
// bootstrap behind the configured reorg window. Claiming a tag Bitcoin does not
// have would let the cursor treat a forkable block as settled.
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

// Block returns a complete observation set or fails. There is no arm that
// commits a block with an input it could not resolve: an unresolved input is a
// debit the ledger would never see, and the balance it leaves behind looks
// exactly like a deposit that never got spent.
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
		// Every block has at least its coinbase. An empty list means verbosity 3
		// was not honoured or the response was truncated, and committing it would
		// record "nothing happened in this block" forever.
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
	// The node's bare-hex spelling is what goes back out on the wire: getblock
	// rejects a 0x-prefixed hash. Normalization happens only on the way into the
	// scan types.
	hash, err := s.rpc.BlockHash(ctx, position)
	if err != nil {
		return "", fmt.Errorf("read Bitcoin block hash at %d: %w", position, err)
	}
	if strings.TrimSpace(hash) == "" {
		return "", fmt.Errorf("Bitcoin node returned no block hash at %d", position)
	}
	return hash, nil
}

// rpcHeader is the identity subset of a getblock response at any verbosity.
// Height and Time are pointers so a response missing them fails loudly instead
// of decoding as block 0 at the Unix epoch.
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
	// Coinbase carries the arbitrary script of a block's generation input and
	// replaces txid/vout entirely. Its presence is how a coinbase is recognised.
	Coinbase string      `json:"coinbase"`
	TxID     string      `json:"txid"`
	Vout     *uint32     `json:"vout"`
	Prevout  *rpcPrevout `json:"prevout"`
}

// rpcPrevout is the verbosity-3 addition: the output this input spends.
type rpcPrevout struct {
	Value        *decimal.Decimal `json:"value"`
	ScriptPubKey rpcScriptPubKey  `json:"scriptPubKey"`
}

type rpcVout struct {
	Value        *decimal.Decimal `json:"value"`
	N            *uint32          `json:"n"`
	ScriptPubKey rpcScriptPubKey  `json:"scriptPubKey"`
}

// rpcScriptPubKey.Address is absent whenever the script has no well-defined
// address — OP_RETURN, bare multisig, P2PK, anything non-standard. That is real
// data, not a read failure, and it is passed through empty rather than guessed.
type rpcScriptPubKey struct {
	Address string `json:"address"`
}

func headerOf(position uint64, header rpcHeader) (scan.BlockHeader, error) {
	hash, err := normalizeHash("block hash", header.Hash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	// Genesis carries no previousblockhash, so this refuses block 0 outright.
	// That is correct: the scanner requires a parent hash on its anchor block,
	// and "0x" would be a hash no block ever equals.
	parentHash, err := normalizeHash("block parent hash", header.PreviousBlockHash)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	if header.Height == nil {
		return scan.BlockHeader{}, fmt.Errorf("Bitcoin block %s reports no height", hash)
	}
	if *header.Height != position {
		// A node answering with a different block than the one asked for would
		// advance the cursor past blocks nobody ever read.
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
	// Position and shape are cross-checked rather than assumed. Marking a
	// transaction coinbase suppresses its input effects and its fee, so trusting
	// "index 0" alone would erase every debit of a real transaction the moment a
	// node returned a list in an unexpected order.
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
		// n is the outpoint's index and is half of the effect's identity; taking
		// the array position instead would misattribute every output of a
		// response that was truncated at the front.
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
			Index: *vout.N,
			// Verbatim. base58check and bech32 are case-significant, and a folded
			// address is a string no real address equals — every predicate over it
			// matches nothing, silently.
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
		// An empty address here means the spent script had no address (bare
		// multisig, anything non-standard). It is passed through EMPTY rather than
		// guessed, and the decoder then counts its value toward the fee while
		// emitting no effect for it — see decoder.go's input loop. It must not be
		// made an error: mainnet legitimately contains such spends, and a decode
		// failure does not advance the cursor, so one would halt ingestion forever.
		Address:  vin.Prevout.ScriptPubKey.Address,
		ValueSat: value,
	}, nil
}

// satoshisOf converts a node's BTC amount to an exact integer satoshi count.
//
// Bitcoin reports value as a JSON decimal in BTC, and 0.00012345 has no exact
// binary representation: a float64 round-trip loses satoshis, and multiplying a
// float by 1e8 loses more. The whole conversion therefore stays in base-10 — a
// shift of the decimal point — and a result that is not a whole satoshi is a
// node answering nonsense rather than something to round.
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
