// Package txsize estimates Bitcoin transaction virtual size and the dust limit,
// shared by the UTXO reservation lane and the withdrawal signer so the two
// cannot disagree: a short reservation cannot pay its fee, a long one hands
// the surplus to a miner. Every figure may be high and never low; an
// under-estimate is a transaction below the relay floor no node propagates.
package txsize

import "github.com/btcsuite/btcd/txscript/v2"

// Per-input virtual sizes, witness discount applied: 36 bytes of outpoint + a
// script length + 4 of sequence, plus unlocking data, which for segwit lives
// in the witness at quarter weight.
const (
	// P2TR key-path: 41 base + 65 witness bytes / 4, rounded up.
	inputVBytesP2TR = 58
	// P2WPKH: 41 base + 108 witness bytes / 4.
	inputVBytesP2WPKH = 68
	// P2SH-wrapped P2WPKH: as above plus the 23-byte redeem script in the
	// scriptSig, which takes no witness discount.
	inputVBytesP2SHWrapped = 91
	// Legacy P2PKH, and the fallback for anything unrecognised: the largest
	// common input keeps the estimate high.
	inputVBytesLegacy = 148
)

// dustRelayFeeSatPerVByte is Bitcoin Core's DUST_RELAY_TX_FEE, 3000 sat/kvB;
// Core will not relay a transaction that creates an output below it.
const dustRelayFeeSatPerVByte = 3

// transactionOverheadVBytes is version(4) + segwit marker(1) + flag(1) +
// locktime(4) + one byte per count varint, which holds until 253 inputs or
// outputs; reservation bounds inputs far below that.
const transactionOverheadVBytes = 4 + 1 + 1 + 4 + 1 + 1

// InputVBytes estimates the virtual size of one input spending scriptPubKey.
// An unrecognised script yields the legacy figure: guessing small would under-fund the fee.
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

// OutputVBytes is the exact serialized size of an output paying to
// scriptPubKey: 8 bytes of value, the script length varint, and the script.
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

// Core's own spend-cost constants from GetDustThreshold, not the estimates
// above: Core only asks whether the script is a witness program, and adds
// 32 + 4 + 1 + 4 plus 107 signature bytes at quarter weight for a witness
// program and in full otherwise.
const (
	dustSpendVBytesWitness = 32 + 4 + 1 + (107 / 4) + 4 // 67
	dustSpendVBytesLegacy  = 32 + 4 + 1 + 107 + 4       // 148
)

// DustLimit is the smallest value an output paying scriptPubKey may carry.
// Core prices an output against the cost of eventually spending it at the dust
// relay rate, and an output below the limit makes the whole transaction
// non-standard. It must match Core exactly, not use InputVBytes: the estimates
// put the limit below Core's for P2SH and P2TR, the default change type.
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
