package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/btcsuite/btcd/chaincfg/v2"
	btchash "github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Raw JSON throughout: amounts must never pass through float64.
type RPC interface {
	BlockCount(context.Context) (uint64, error)
	BlockHash(context.Context, uint64) (string, error)
	// Headers: verbosity 1, small.
	Block(ctx context.Context, hash string, verbosity int) (json.RawMessage, error)
	// getblock at verbosity 3, handed over just inside its result object and read as it arrives.
	StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error
}

// Core omits prevout silently without undo data; needs Core >= 25, unpruned past the scan range.
var ErrPrevoutUnavailable = errors.New("Bitcoin node did not return input prevouts")

// The scanner's named wait on a node whose answer no valid block could produce.
const NodeResponseTooLarge = "bitcoin_node_response_too_large"

const blockVerbosity = 3

const headerVerbosity = 1

// One input or output rendered: a 10,000-byte script, a witness of up to the block's 4 MB, in hex and asm.
const maxElementBytes = 64 << 20

// A block's 1 MB of non-witness bytes holds at most ~16,600 of the smallest transactions.
const maxBlockTransactions = 100_000

// A block's 4M weight units hold at most ~111,000 of the smallest outputs, 36 units each, and fewer inputs.
const maxTransactionElements = 200_000

var errTooManyElements = fmt.Errorf("a transaction of more than %d inputs and outputs", maxTransactionElements)

type RPCSource struct {
	rpc   RPC
	clock func() time.Time
	// The network whose work every block read is held to; nil only for tests that invent blocks.
	params *chaincfg.Params

	mu   sync.Mutex
	bits map[btchash.Hash]uint32
}

type RPCSourceConfig struct {
	Clock  func() time.Time
	Params *chaincfg.Params
	// Only tests that invent blocks set it: their blocks are read as the node writes them, unproven.
	TestBlocksWithoutProof bool
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Bitcoin RPC is required")
	}
	if config.Params == nil && !config.TestBlocksWithoutProof {
		return nil, errors.New("Bitcoin source requires the network's parameters, to hold each block to its work")
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	source := &RPCSource{rpc: rpc, clock: clock, bits: make(map[btchash.Hash]uint32)}
	if !config.TestBlocksWithoutProof {
		source.params = config.Params
	}
	return source, nil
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
	read, err := headerOf(position, header)
	if err != nil || s.params == nil {
		return read, err
	}
	// The anchor a scanner provisions on, and each header a reorg walk compares, proves itself first.
	if err := s.provenAt(position, nodeHash, header, nil); err != nil {
		return scan.BlockHeader{}, err
	}
	return read, nil
}

// The header hashes to the hash the node named at position, under work its network allows and mainnet's floor there.
func (s *RPCSource) provenAt(position uint64, nodeHash string, raw rpcHeader, into *wire.BlockHeader) error {
	proven, err := provenHeader(s.params, raw)
	if err == nil && !strings.EqualFold(bare(raw.Hash), bare(nodeHash)) {
		err = errors.New("the node answered for another block than the one it named at that height")
	}
	if err == nil {
		err = meetsFloor(s.params, position, proven)
	}
	if err != nil {
		return unproven(position, err)
	}
	if into != nil {
		*into = proven
	}
	return nil
}

// All or nothing: an unresolved input is a debit the ledger would never see. Each input and output is
// read as it arrives, so a block of any size is read; Core writes the header before the transactions.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
	visit func(Observation) error,
) (scan.BlockHeader, error) {
	nodeHash, err := s.blockHash(ctx, position)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	var header *scan.BlockHeader
	var proven wire.BlockHeader
	var txids []btchash.Hash
	err = s.rpc.StreamBlock(ctx, nodeHash, func(stream *httpclient.JSONStream) error {
		var raw rpcHeader
		count, hexRead := uint64(0), 0
		err := stream.Fields(func(key string) error {
			switch key {
			case "hash":
				return stream.Decode(&raw.Hash)
			case "height":
				return stream.Decode(&raw.Height)
			case "time":
				return stream.Decode(&raw.Time)
			case "previousblockhash":
				return stream.Decode(&raw.PreviousBlockHash)
			case "version":
				return stream.Decode(&raw.Version)
			case "merkleroot":
				return stream.Decode(&raw.MerkleRoot)
			case "bits":
				return stream.Decode(&raw.Bits)
			case "nonce":
				return stream.Decode(&raw.Nonce)
			case "tx":
				read, err := headerOf(position, raw)
				if err != nil {
					return err
				}
				// Before any transaction is read: an invented block costs no more than its header.
				if s.params != nil {
					if err := s.provenAt(position, nodeHash, raw, &proven); err != nil {
						return err
					}
				}
				header = &read
				return stream.Array(func() error {
					if count == maxBlockTransactions {
						return tooLarge(position, fmt.Errorf("more than %d transactions", maxBlockTransactions))
					}
					count++
					transaction, err := readTransaction(stream, false, s.params == nil)
					if err != nil {
						return err
					}
					// Before the merkle root can refuse them: a block's 4 MB of bytes is 8 MB of hex in all.
					if hexRead += len(transaction.Hex); hexRead > maxTransactionHex {
						return tooLarge(position, fmt.Errorf("more than %d hex characters of transactions", maxTransactionHex))
					}
					observation, err := observationOf(read, count-1, transaction)
					if err != nil {
						return err
					}
					if s.params != nil {
						txid, outputs, err := provenTransaction(s.params, transaction)
						if errors.Is(err, errTooManyElements) {
							return err
						}
						if err != nil {
							return unproven(position, fmt.Errorf("transaction %d: %w", count-1, err))
						}
						observation.Outputs, txids = outputs, append(txids, txid)
					}
					return visit(observation)
				})
			}
			return stream.Skip()
		})
		if errors.Is(err, httpclient.ErrElementTooLarge) || errors.Is(err, errTooManyElements) {
			return tooLarge(position, fmt.Errorf("%w, %d transactions in", err, count))
		}
		if err == nil && count == 0 {
			err = fmt.Errorf("Bitcoin block %d returned no transactions", position)
		}
		return err
	})
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("read Bitcoin block %d: %w", position, err)
	}
	if s.params != nil {
		if err := s.proveBlock(ctx, position, proven, txids); err != nil {
			return scan.BlockHeader{}, err
		}
	}
	return *header, nil
}

// After its transactions: their ids must be the header's merkle root, and its work its parent's, retargeted.
func (s *RPCSource) proveBlock(ctx context.Context, position uint64, header wire.BlockHeader, txids []btchash.Hash) error {
	root, mutated := merkleRoot(txids)
	if mutated {
		return unproven(position, errors.New("it lists a transaction twice where the merkle tree pairs them"))
	}
	if root != header.MerkleRoot {
		return unproven(position, fmt.Errorf("its transactions hash to the merkle root %s, not to its header's", root))
	}
	// A testnet may mine any block at its limit, so there its parent's work bounds nothing.
	if s.params.ReduceMinDifficulty {
		return nil
	}
	parentBits, err := s.parentBits(ctx, header.PrevBlock)
	if errors.Is(err, errUnprovenParent) {
		return unproven(position, err)
	}
	if err != nil {
		return fmt.Errorf("read Bitcoin block %d: %w", position, err)
	}
	if err := followsParent(s.params, position, header.Bits, parentBits); err != nil {
		return unproven(position, err)
	}
	s.remember(header.BlockHash(), header.Bits)
	return nil
}

func tooLarge(position uint64, err error) error {
	return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
		"Bitcoin block %d: the answer holds %w, more than any valid block does, so the node or a proxy in front "+
			"of it is broken; point BITCOIN_NODE_URL at another node, and report it if a healthy node answers the "+
			"same", position, err)}
}

// One transaction, an input and an output at a time: prevouts can render a transaction in gigabytes.
// Without keepScripts the scripts go as they are read, as the scanner keeps addresses and values only.
// Without outputs they are skipped: a proven block's come from the transaction's own bytes.
func readTransaction(stream *httpclient.JSONStream, keepScripts, outputs bool) (rpcTransaction, error) {
	if err := stream.Open('{'); err != nil {
		return rpcTransaction{}, err
	}
	var transaction rpcTransaction
	err := stream.Fields(func(key string) error {
		switch key {
		case "txid":
			return stream.Decode(&transaction.TxID)
		case "hex":
			return stream.Decode(&transaction.Hex)
		case "vout":
			if !outputs {
				return stream.Skip()
			}
			fallthrough
		case "vin":
			return stream.Array(func() error {
				if len(transaction.Vin)+len(transaction.Vout) == maxTransactionElements {
					return errTooManyElements
				}
				if key == "vin" {
					var vin rpcVin
					if err := stream.Decode(&vin); err != nil {
						return err
					}
					if vin.Prevout != nil && !keepScripts {
						vin.Prevout.ScriptPubKey.Hex = ""
					}
					transaction.Vin = append(transaction.Vin, vin)
					return nil
				}
				var vout rpcVout
				if err := stream.Decode(&vout); err != nil {
					return err
				}
				if !keepScripts {
					vout.ScriptPubKey.Hex = ""
				}
				transaction.Vout = append(transaction.Vout, vout)
				return nil
			})
		}
		return stream.Skip()
	})
	return transaction, err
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
	Version           *int32  `json:"version"`
	MerkleRoot        string  `json:"merkleroot"`
	Bits              string  `json:"bits"`
	Nonce             *uint32 `json:"nonce"`
}

type rpcTransaction struct {
	TxID string    `json:"txid"`
	Vin  []rpcVin  `json:"vin"`
	Vout []rpcVout `json:"vout"`
	Hex  string    `json:"hex"`
}

type rpcVin struct {
	Coinbase string      `json:"coinbase"`
	TxID     string      `json:"txid"`
	Vout     *uint32     `json:"vout"`
	Prevout  *rpcPrevout `json:"prevout"`
}

type rpcPrevout struct {
	Value        *rpcAmount      `json:"value"`
	ScriptPubKey rpcScriptPubKey `json:"scriptPubKey"`
}

type rpcVout struct {
	Value        *rpcAmount      `json:"value"`
	N            *uint32         `json:"n"`
	ScriptPubKey rpcScriptPubKey `json:"scriptPubKey"`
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
		observation.Outputs = append(observation.Outputs, Output{
			Index:    *vout.N,
			Address:  vout.ScriptPubKey.Address,
			ValueSat: vout.Value.sat,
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
	return Input{
		PrevTxID: vin.TxID,
		PrevVout: *vin.Vout,
		// Empty for bare multisig and non-standard scripts; mainnet has such spends, so never an error.
		Address:  vin.Prevout.ScriptPubKey.Address,
		ValueSat: vin.Prevout.Value.sat,
	}, nil
}

// A BTC value as Core writes it, read straight into satoshis: digits, a point and at most 8 decimals. An exponent, a
// sign or a longer number is refused before any arithmetic and never echoed: a 12-byte exponent costs gigabytes.
type rpcAmount struct{ sat int64 }

func (a *rpcAmount) UnmarshalJSON(raw []byte) error {
	whole, fraction, pointed := strings.Cut(string(raw), ".")
	if len(raw) > 2*bitcoinDecimals+1 || !digits(whole, bitcoinDecimals) || (pointed && !digits(fraction, len(fraction))) {
		return errors.New("value is not a plain decimal of at most 8 digits each side of the point")
	}
	if len(fraction) > bitcoinDecimals {
		return errors.New("value is not a whole number of satoshis")
	}
	sat, _ := strconv.ParseInt(whole+fraction+strings.Repeat("0", bitcoinDecimals-len(fraction)), 10, 64)
	if sat > maxMoneySat {
		return errors.New("value exceeds the total supply")
	}
	a.sat = sat
	return nil
}

// Satoshis reads a raw JSON BTC value by the same rules, for a caller that decodes the rest of the answer itself.
func Satoshis(raw []byte) (int64, error) {
	var amount rpcAmount
	err := amount.UnmarshalJSON(raw)
	return amount.sat, err
}

// 1 to most ASCII digits.
func digits(text string, most int) bool {
	if text == "" || len(text) > most {
		return false
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
