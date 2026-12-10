package bitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/btcsuite/btcd/chaincfg/v2"
	btchash "github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// The scanner's named wait on a block that does not prove itself: its header, work, merkle root or transaction bytes.
const NodeBlockUnproven = "bitcoin_node_block_unproven"

// A block's transactions together, and so each, are at most 4,000,000 weight units: 4 MB of bytes, 8 MB of hex.
const maxTransactionHex = 8_000_000

// What the network made can be checked without trusting the node: a block's header hashes to its hash under work its
// network allows, its merkle root covers its txids, and each txid hashes its transaction's bytes.
func unproven(position uint64, err error) error {
	return &scan.ReadFailure{Reason: NodeBlockUnproven, Err: fmt.Errorf(
		"%w: Bitcoin block %d does not prove itself: %w; the network never made it, so the node or something "+
			"between it and this install is broken or lying: point BITCOIN_NODE_URL at a node you trust and recreate "+
			"the api", ErrInvalidObservation, position, err)}
}

// The 80 bytes the network hashes, from the node's fields: they must hash to the hash it named, under a target its
// network allows that the hash meets.
func provenHeader(params *chaincfg.Params, raw rpcHeader) (wire.BlockHeader, error) {
	if raw.Version == nil || raw.Time == nil || raw.Nonce == nil {
		return wire.BlockHeader{}, errors.New("its header carries no version, time or nonce")
	}
	if *raw.Time < 0 || *raw.Time > math.MaxUint32 {
		return wire.BlockHeader{}, errors.New("its time does not fit the header's 32 bits")
	}
	bits, err := strconv.ParseUint(raw.Bits, 16, 32)
	if err != nil || len(raw.Bits) != 8 {
		return wire.BlockHeader{}, errors.New("its bits are not 8 hex digits")
	}
	header := wire.BlockHeader{
		Version: *raw.Version, Timestamp: time.Unix(*raw.Time, 0), Bits: uint32(bits), Nonce: *raw.Nonce,
	}
	var named btchash.Hash
	// Only genesis has no parent.
	if raw.PreviousBlockHash != "" && btchash.DecodeStrict(&header.PrevBlock, bare(raw.PreviousBlockHash)) != nil ||
		btchash.DecodeStrict(&header.MerkleRoot, bare(raw.MerkleRoot)) != nil ||
		btchash.DecodeStrict(&named, bare(raw.Hash)) != nil {
		return wire.BlockHeader{}, errors.New("its hash, parent or merkle root is not 64 hex digits")
	}
	if header.BlockHash() != named {
		return wire.BlockHeader{}, fmt.Errorf("its header hashes to %s, not to the hash %s named", header.BlockHash(), named)
	}
	target := compactTarget(header.Bits)
	if target.Sign() <= 0 || target.Cmp(params.PowLimit) > 0 {
		return wire.BlockHeader{}, fmt.Errorf("its bits %08x name no target the network allows", header.Bits)
	}
	if hashNumber(named).Cmp(target) > 0 {
		return wire.BlockHeader{}, fmt.Errorf("its hash is above the target its bits %08x name", header.Bits)
	}
	return header, nil
}

// Mainnet's checkpoint, the first block of the retarget period current at the release: a node cannot anchor the scanner,
// or serve a history read, on a chain of less work than this one's, eased only as fast as retargets allow.
const (
	checkpointHeight = 975_744
	checkpointHash   = "0000000000000000000123e2681e2f82acdcb9430a15eec24cc85b400691d479"
	checkpointBits   = 0x17021673
)

// The easiest target mainnet allows at a height: the checkpoint's, 4x easier per retarget between them (Core's clamp,
// either way; below it one bit more, for the compact form's rounding), never past the limit. Nil elsewhere.
func workFloor(params *chaincfg.Params, height uint64) *big.Int {
	if params.Net != wire.MainNet {
		return nil
	}
	interval := uint64(params.TargetTimespan / params.TargetTimePerBlock) //nolint:gosec // G115: chaincfg's 2016 blocks
	from, at := uint64(checkpointHeight)/interval, height/interval
	shift := 2 * (max(from, at) - min(from, at))
	if at < from {
		shift++
	}
	floor := new(big.Int).Lsh(compactTarget(checkpointBits), uint(min(shift, 256)))
	if floor.Cmp(params.PowLimit) > 0 {
		return params.PowLimit
	}
	return floor
}

// A proven header on mainnet is held to the floor at its height, and at the checkpoint is the checkpoint.
func meetsFloor(params *chaincfg.Params, height uint64, header wire.BlockHeader) error {
	floor := workFloor(params, height)
	switch {
	case floor == nil:
		return nil
	case compactTarget(header.Bits).Cmp(floor) > 0:
		return fmt.Errorf("its bits %08x ask less work than mainnet held near height %d (checkpoint %d)",
			header.Bits, height, checkpointHeight)
	case height == checkpointHeight && header.BlockHash().String() != checkpointHash:
		return fmt.Errorf("it is not mainnet's checkpoint block %s", checkpointHash)
	}
	return nil
}

// Work can drop only at a retarget, by at most the network's factor.
func followsParent(params *chaincfg.Params, height uint64, bits, parentBits uint32) error {
	interval := uint64(params.TargetTimespan / params.TargetTimePerBlock) //nolint:gosec // G115: chaincfg's 2016 blocks
	if params.PoWNoRetargeting || height%interval != 0 {
		if bits != parentBits {
			return fmt.Errorf("its bits %08x differ from its parent's %08x inside a retarget period", bits, parentBits)
		}
		return nil
	}
	ceiling := new(big.Int).Mul(compactTarget(parentBits), big.NewInt(params.RetargetAdjustmentFactor))
	if compactTarget(bits).Cmp(ceiling) > 0 {
		return fmt.Errorf("its bits %08x ask less than a %dth of its parent's %08x work at a retarget",
			bits, params.RetargetAdjustmentFactor, parentBits)
	}
	return nil
}

// The transaction's own bytes: they must hash to its txid and spend the outpoints the node listed for its inputs. Its
// outputs, values and addresses are read from them, never from the node's rendering.
func provenTransaction(params *chaincfg.Params, transaction rpcTransaction) (btchash.Hash, []Output, error) {
	if transaction.Hex == "" {
		return btchash.Hash{}, nil, errors.New("carries no transaction bytes")
	}
	if len(transaction.Hex) > maxTransactionHex {
		return btchash.Hash{}, nil, errTooManyElements
	}
	raw, err := hex.DecodeString(transaction.Hex)
	var tx wire.MsgTx
	reader := bytes.NewReader(raw)
	if err != nil || !countsFit(raw) || tx.Deserialize(reader) != nil || reader.Len() != 0 {
		return btchash.Hash{}, nil, errors.New("its bytes are not one transaction")
	}
	txid := tx.TxHash()
	var named btchash.Hash
	if btchash.DecodeStrict(&named, bare(transaction.TxID)) != nil || named != txid {
		return btchash.Hash{}, nil, fmt.Errorf("its bytes hash to %s, not to the txid named", txid)
	}
	if len(tx.TxIn)+len(tx.TxOut) > maxTransactionElements {
		return btchash.Hash{}, nil, errTooManyElements
	}
	if len(tx.TxIn) != len(transaction.Vin) {
		return btchash.Hash{}, nil, fmt.Errorf("%s spends %d outpoints, not the %d inputs listed",
			txid, len(tx.TxIn), len(transaction.Vin))
	}
	for index, input := range tx.TxIn {
		vin, spent := transaction.Vin[index], input.PreviousOutPoint
		coinbase := spent.Index == math.MaxUint32 && spent.Hash == btchash.Hash{}
		var listed btchash.Hash
		if (vin.Coinbase != "") != coinbase || !coinbase && (vin.Vout == nil || *vin.Vout != spent.Index ||
			btchash.DecodeStrict(&listed, bare(vin.TxID)) != nil || listed != spent.Hash) {
			return btchash.Hash{}, nil, fmt.Errorf("%s input %d spends %s, not the outpoint listed", txid, index, spent)
		}
	}
	outputs := make([]Output, 0, len(tx.TxOut))
	for index, output := range tx.TxOut {
		if output.Value < 0 || output.Value > maxMoneySat {
			return btchash.Hash{}, nil, fmt.Errorf("%s output %d holds no amount of bitcoin", txid, index)
		}
		outputs = append(outputs, Output{
			Index: uint32(index), Address: addressOf(output.PkScript, params), ValueSat: output.Value,
		})
	}
	return txid, outputs, nil
}

// btcd sizes each slice by its count before reading what it counts: 9 bytes claiming 818,400 inputs allocated 85 MiB.
// Each count is first held to what the bytes left can hold: an input takes 41 at least, an output 9, anything else 1.
func countsFit(raw []byte) bool {
	reader := bytes.NewReader(raw)
	fits := true
	skip := func(size uint64) {
		if fits = fits && size <= uint64(reader.Len()); fits { //nolint:gosec // G115: a length is never negative
			_, _ = reader.Seek(int64(size), io.SeekCurrent) //nolint:gosec // G115: at most reader.Len()
		}
	}
	count := func(least uint64) uint64 {
		if !fits {
			return 0
		}
		n, err := wire.ReadVarInt(reader, 0)
		if fits = err == nil && n <= uint64(reader.Len())/least; !fits { //nolint:gosec // G115: a length is never negative
			return 0
		}
		return n
	}
	skip(4)
	inputs := count(41)
	// A zero count is the segwit marker; the flag after it is btcd's to check.
	segwit := fits && inputs == 0
	if segwit {
		skip(1)
		inputs = count(41)
	}
	for range inputs {
		skip(36)
		skip(count(1))
		skip(4)
	}
	for range count(9) {
		skip(8)
		skip(count(1))
	}
	if segwit {
		for range inputs {
			for range count(1) {
				skip(count(1))
			}
		}
	}
	return fits
}

// The address Core names for a script; none for bare keys, multisig and non-standard scripts.
func addressOf(script []byte, params *chaincfg.Params) string {
	class, addresses, _, err := txscript.ExtractPkScriptAddrs(script, params)
	if err != nil || len(addresses) != 1 {
		return ""
	}
	switch class {
	case txscript.PubKeyHashTy, txscript.ScriptHashTy, txscript.WitnessV0PubKeyHashTy,
		txscript.WitnessV0ScriptHashTy, txscript.WitnessV1TaprootTy, txscript.PayToAnchorTy:
		return addresses[0].EncodeAddress()
	}
	return ""
}

// Bitcoin's merkle root; mutated reports two equal hashes paired, the duplication that leaves a root unchanged.
func merkleRoot(txids []btchash.Hash) (root btchash.Hash, mutated bool) {
	level := append([]btchash.Hash(nil), txids...)
	var pair [2 * btchash.HashSize]byte
	for len(level) > 1 {
		for index := 0; index+1 < len(level); index += 2 {
			if level[index] == level[index+1] {
				mutated = true
			}
		}
		if len(level)%2 == 1 {
			level = append(level, level[len(level)-1])
		}
		for index := 0; index < len(level)/2; index++ {
			copy(pair[:btchash.HashSize], level[2*index][:])
			copy(pair[btchash.HashSize:], level[2*index+1][:])
			level[index] = btchash.DoubleHashH(pair[:])
		}
		level = level[:len(level)/2]
	}
	return level[0], mutated
}

// Bitcoin's compact target: a 3-byte mantissa, a sign bit and a byte exponent.
func compactTarget(bits uint32) *big.Int {
	mantissa, exponent := int64(bits&0x007fffff), uint(bits>>24)
	target := big.NewInt(mantissa)
	if exponent <= 3 {
		target.Rsh(target, 8*(3-exponent))
	} else {
		target.Lsh(target, 8*(exponent-3))
	}
	if bits&0x00800000 != 0 {
		target.Neg(target)
	}
	return target
}

// A hash read as the number the network compares with its target.
func hashNumber(hash btchash.Hash) *big.Int {
	var reversed [btchash.HashSize]byte
	for index := range hash {
		reversed[btchash.HashSize-1-index] = hash[index]
	}
	return new(big.Int).SetBytes(reversed[:])
}

func bare(hash string) string { return strings.TrimPrefix(strings.TrimSpace(hash), "0x") }

var errUnprovenParent = errors.New("its parent's header does not prove itself")

// A parent's header, read once by its hash: its bits are what the child's work is held to.
func (s *RPCSource) parentBits(ctx context.Context, parent btchash.Hash) (uint32, error) {
	s.mu.Lock()
	bits, known := s.bits[parent]
	s.mu.Unlock()
	if known {
		return bits, nil
	}
	raw, err := s.rpc.Block(ctx, parent.String(), headerVerbosity)
	if err != nil {
		return 0, fmt.Errorf("read its parent %s's header: %w", parent, err)
	}
	var header rpcHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		return 0, fmt.Errorf("decode its parent %s's header: %w", parent, err)
	}
	proven, err := provenHeader(s.params, header)
	if err == nil && proven.BlockHash() != parent {
		err = errors.New("the node answered for another block")
	}
	if err != nil {
		return 0, fmt.Errorf("%w (%s): %w", errUnprovenParent, parent, err)
	}
	s.remember(parent, proven.Bits)
	return proven.Bits, nil
}

// Proven blocks' bits by hash, so the next block's parent is not read again; a few thousand at most.
func (s *RPCSource) remember(hash btchash.Hash, bits uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bits) >= 4096 {
		clear(s.bits)
	}
	s.bits[hash] = bits
}
