// Package txsize sizes Bitcoin transactions for both reservation and signing; figures may be high, never low.
package txsize

import "github.com/btcsuite/btcd/txscript/v2"

const (
	// P2TR key-path: 41 base + 65 witness bytes / 4, rounded up.
	inputVBytesP2TR = 58
	// P2WPKH: 41 base + 108 witness bytes / 4.
	inputVBytesP2WPKH = 68
	// P2SH-P2WPKH: as above plus the 23-byte scriptSig, which gets no witness discount.
	inputVBytesP2SHWrapped = 91
	// Legacy P2PKH, also the fallback for anything unrecognised: the largest common input keeps the estimate high.
	inputVBytesLegacy = 148
)

// Bitcoin Core's DUST_RELAY_TX_FEE (3000 sat/kvB).
const dustRelayFeeSatPerVByte = 3

// version + marker + flag + locktime + two 1-byte count varints (valid below 253 inputs or outputs).
const transactionOverheadVBytes = 4 + 1 + 1 + 4 + 1 + 1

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

func OutputVBytes(scriptPubKey []byte) int {
	return 8 + varIntSize(uint64(len(scriptPubKey))) + len(scriptPubKey)
}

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

// Core's GetDustThreshold spend costs, not the estimates above: it only asks whether the script is a witness program.
const (
	dustSpendVBytesWitness = 32 + 4 + 1 + (107 / 4) + 4 // 67
	dustSpendVBytesLegacy  = 32 + 4 + 1 + 107 + 4       // 148
)

// Must match Core exactly; InputVBytes would put P2SH and P2TR under Core's limit.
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
