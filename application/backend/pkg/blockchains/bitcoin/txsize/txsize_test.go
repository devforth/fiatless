package txsize

import "testing"

// Dust values from Core's GetDustThreshold, never derived from this package, or the test agrees with its bugs.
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
		// OP_HASH160 <20> OP_EQUAL, 23 bytes. Not a witness program, so Core charges the full 148-byte spend.
		"p2sh": {script: append([]byte{0xa9, 0x14}, append(make([]byte, 20), 0x87)...), wantDust: 540},
		// OP_0 <20> — 22 bytes.
		"p2wpkh": {script: append([]byte{0x00, 0x14}, make([]byte, 20)...), wantDust: 294},
		// OP_0 <32> — 34 bytes.
		"p2wsh": {script: append([]byte{0x00, 0x20}, make([]byte, 32)...), wantDust: 330},
		// OP_1 <32> — 34 bytes.
		"p2tr": {script: append([]byte{0x51, 0x20}, make([]byte, 32)...), wantDust: 330},
	}
}

func TestDustLimitMatchesBitcoinCore(t *testing.T) {
	for name, testCase := range scripts() {
		t.Run(name, func(t *testing.T) {
			if got := DustLimit(testCase.script); got != testCase.wantDust {
				t.Fatalf("dust limit = %d, Bitcoin Core says %d", got, testCase.wantDust)
			}
		})
	}
}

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

func TestInputEstimatesAreNeverUnderTheirRealCost(t *testing.T) {
	for name, minimum := range map[string]int{
		// P2TR key-path: 41 base + 65 witness bytes / 4 = 57.25.
		"p2tr": 58,
		// P2WPKH: 41 base + 108 witness bytes / 4 = 68.
		"p2wpkh": 68,
		// The same witness plus a 23-byte scriptSig with no witness discount.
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
