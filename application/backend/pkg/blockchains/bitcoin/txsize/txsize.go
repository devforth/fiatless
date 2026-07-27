// Package txsize estimates Bitcoin transaction virtual size and the dust limit.
//
// It exists at this layer because two callers need the same numbers and must not
// disagree about them: the UTXO reservation lane, which decides how much value to
// reserve, and the withdrawal signer, which builds the transaction that value has
// to cover. If those two estimates drift apart the reservation is either short —
// and the signed transaction cannot pay its own fee — or long, and the surplus is
// silently handed to a miner.
//
// Every figure here is an estimate that is allowed to be HIGH and never low.
// Over-estimating vsize over-reserves by a few hundred satoshis; under-estimating
// it produces a transaction below the relay fee floor, which no node will
// propagate and no operator will see fail.
package txsize

import "github.com/btcsuite/btcd/txscript/v2"

// Per-input virtual sizes, witness discount already applied.
//
// An input is 36 bytes of outpoint + a script length + 4 bytes of sequence, plus
// its unlocking data. For a segwit input that unlocking data lives in the witness
// and is charged at one quarter weight, which is why a P2WPKH input costs less
// than half a P2PKH one.
const (
	// P2TR key-path: 41 base + 65 witness bytes / 4, rounded up.
	inputVBytesP2TR = 58
	// P2WPKH: 41 base + 108 witness bytes / 4.
	inputVBytesP2WPKH = 68
	// P2SH-wrapped P2WPKH: as above plus the 23-byte redeem script in the
	// scriptSig, which takes no witness discount.
	inputVBytesP2SHWrapped = 91
	// Legacy P2PKH, and the fallback for anything unrecognised. Using the
	// largest common input for the unknown case keeps the estimate high rather
	// than low, which is the only safe direction.
	inputVBytesLegacy = 148
)

// dustRelayFeeSatPerVByte is Bitcoin Core's DUST_RELAY_TX_FEE, 3000 sat/kvB.
// An output is dust when it would cost more than a third of its own value to
// spend at this rate, and Core will not relay a transaction that creates one.
const dustRelayFeeSatPerVByte = 3

// transactionOverheadVBytes is version(4) + segwit marker(1) + flag(1) +
// locktime(4), plus one byte each for the input and output count varints.
//
// The counts are assumed to fit in a single byte, which holds until a
// transaction has 253 inputs or outputs. Reservation bounds the input count far
// below that, and the shortfall would be two bytes.
const transactionOverheadVBytes = 4 + 1 + 1 + 4 + 1 + 1

// InputVBytes estimates the virtual size of one input spending scriptPubKey.
//
// An unrecognised script yields the legacy figure. That is deliberate: a script
// type this deployment cannot classify is one whose witness size it also cannot
// know, and guessing small would under-fund the fee.
func InputVBytes(scriptPubKey []byte) int {
	switch {
	case txscript.IsPayToTaproot(scriptPubKey):
		return inputVBytesP2TR
	case txscript.IsPayToWitnessPubKeyHash(scriptPubKey):
		return inputVBytesP2WPKH
	case txscript.IsPayToScriptHash(scriptPubKey):
		return inputVBytesP2SHWrapped
	default:
		return inputVBytesLegacy
	}
}

// OutputVBytes is the serialized size of an output paying to scriptPubKey:
// 8 bytes of value, the script length varint, and the script.
//
// Outputs carry no witness data, so this is an exact size rather than an
// estimate.
func OutputVBytes(scriptPubKey []byte) int {
	return 8 + varIntSize(uint64(len(scriptPubKey))) + len(scriptPubKey)
}

// TransactionVBytes estimates a whole transaction from the scripts it spends and
// the scripts it pays.
func TransactionVBytes(inputScripts, outputScripts [][]byte) int {
	total := transactionOverheadVBytes
	for _, script := range inputScripts {
		total += InputVBytes(script)
	}
	for _, script := range outputScripts {
		total += OutputVBytes(script)
	}
	return total
}

// Core's own spend-cost constants from GetDustThreshold, which are NOT the
// estimates above.
//
// Core does not classify by script type here. It asks one question — is this a
// witness program — and adds a fixed cost: 32 (outpoint hash) + 4 (index) + 1
// (script length) + 4 (sequence), plus 107 signature bytes charged at quarter
// weight for a witness program and in full otherwise.
const (
	dustSpendVBytesWitness = 32 + 4 + 1 + (107 / 4) + 4 // 67
	dustSpendVBytesLegacy  = 32 + 4 + 1 + 107 + 4       // 148
)

// DustLimit is the smallest value an output paying scriptPubKey may carry.
//
// Core prices an output against the cost of eventually spending it: the output's
// own bytes plus the input that will one day consume it, at the dust relay rate.
// This matters because an output below the limit makes the whole transaction
// non-standard — Core answers `dust` and refuses to relay it — so a selector that
// gets this wrong builds transactions the network rejects.
//
// # Why this does not use InputVBytes
//
// It did, and that was a real bug: the per-script estimates above are a signer's
// view of what an input will cost, while Core's dust rule uses two fixed figures
// and only asks whether the script is a witness program. Using the estimates put
// the limit BELOW Core's for P2SH (369 against 540) and P2TR (303 against 330) —
// and P2TR is this deployment's default change type, so a 310-sat change output
// looked fine here and was rejected as dust by every node.
//
// Matching Core exactly is the point; being "close" in the safe direction is not
// good enough when the other side is a consensus-adjacent policy check.
func DustLimit(scriptPubKey []byte) int64 {
	spend := dustSpendVBytesLegacy
	if txscript.IsWitnessProgram(scriptPubKey) {
		spend = dustSpendVBytesWitness
	}
	return int64(OutputVBytes(scriptPubKey)+spend) * dustRelayFeeSatPerVByte
}

func varIntSize(value uint64) int {
	switch {
	case value < 0xfd:
		return 1
	case value <= 0xffff:
		return 3
	case value <= 0xffffffff:
		return 5
	default:
		return 9
	}
}
