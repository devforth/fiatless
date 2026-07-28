package txsize

import "testing"

// scripts is one real scriptPubKey of each standard type, with the dust
// threshold Bitcoin Core's GetDustThreshold produces for it.
//
// These figures are not derived from this package's own estimates on purpose. If
// they were, the test would agree with whatever the code computed and prove
// nothing — which is exactly how P2SH and P2TR came to be under Core's limit.
func scripts() map[string]struct {
	script   []byte
	wantDust int64
} {
	return map[string]struct {
		script   []byte
		wantDust int64
	}{
		// OP_DUP OP_HASH160 <20> OP_EQUALVERIFY OP_CHECKSIG — 25 bytes.
		"p2pkh": {script: append([]byte{0x76, 0xa9, 0x14}, append(make([]byte, 20), 0x88, 0xac)...), wantDust: 546},
		// OP_HASH160 <20> OP_EQUAL — 23 bytes. NOT a witness program, so Core
		// charges the full 148-byte spend.
		"p2sh": {script: append([]byte{0xa9, 0x14}, append(make([]byte, 20), 0x87)...), wantDust: 540},
		// OP_0 <20> — 22 bytes.
		"p2wpkh": {script: append([]byte{0x00, 0x14}, make([]byte, 20)...), wantDust: 294},
		// OP_0 <32> — 34 bytes.
		"p2wsh": {script: append([]byte{0x00, 0x20}, make([]byte, 32)...), wantDust: 330},
		// OP_1 <32> — 34 bytes.
		"p2tr": {script: append([]byte{0x51, 0x20}, make([]byte, 32)...), wantDust: 330},
	}
}

// TestDustLimitMatchesBitcoinCore.
//
// An output below Core's threshold makes the whole transaction non-standard: the
// node answers `dust` and refuses to relay. Being under the real limit means
// building transactions the network rejects — and on this lane a rejected send
// requeues onto coins that cannot be released, so it does not merely fail, it
// wedges. Being over merely rounds a little change into the fee.
func TestDustLimitMatchesBitcoinCore(t *testing.T) {
	for name, testCase := range scripts() {
		t.Run(name, func(t *testing.T) {
			if got := DustLimit(testCase.script); got != testCase.wantDust {
				t.Fatalf("dust limit = %d, Bitcoin Core says %d", got, testCase.wantDust)
			}
		})
	}
}

// TestOutputVBytesIsExact. Outputs carry no witness data, so this is a size, not
// an estimate: 8 value bytes + the script-length varint + the script.
func TestOutputVBytesIsExact(t *testing.T) {
	for name, testCase := range scripts() {
		t.Run(name, func(t *testing.T) {
			want := 8 + 1 + len(testCase.script)
			if got := OutputVBytes(testCase.script); got != want {
				t.Fatalf("output size = %d, want %d", got, want)
			}
		})
	}
}

// TestInputEstimatesAreNeverUnderTheirRealCost. These are a signer's estimates
// and are allowed to be high; low means a transaction below the relay fee floor,
// which no node propagates and no operator sees fail.
func TestInputEstimatesAreNeverUnderTheirRealCost(t *testing.T) {
	for name, minimum := range map[string]int{
		// P2TR key-path: 41 base + 65 witness bytes / 4 = 57.25.
		"p2tr": 58,
		// P2WPKH: 41 base + 108 witness bytes / 4 = 68.
		"p2wpkh": 68,
		// P2SH-wrapped P2WPKH: the same witness, plus a 23-byte scriptSig
		// carrying the redeem script, which takes NO witness discount. A
		// deployment allocating BIP-49 addresses pays this on every input, and
		// pricing it as native segwit under-funds every one of them.
		"p2sh": 91,
		// Anything unclassifiable must fall back to the largest common input.
		"p2pkh": 148,
	} {
		t.Run(name, func(t *testing.T) {
			if got := InputVBytes(scripts()[name].script); got < minimum {
				t.Fatalf("input estimate %d is below the real cost %d", got, minimum)
			}
		})
	}
}
