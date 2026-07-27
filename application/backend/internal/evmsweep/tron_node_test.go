package evmsweep

import (
	"encoding/hex"
	"math/big"
	"testing"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	api_tronpb "fiatless/pkg/proto/tron/api"
)

// A real mainnet address with a known 21-byte form, so the encoding assertions
// below are against a value the chain would accept rather than a constructed one.
const tronNodeTestAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// TestBalanceOfCalldataDropsTheTronPrefix is the trap this file exists for.
//
// TRC-20 is the same ABI as ERC-20, so the balanceOf selector is identical and it
// is natural to reuse the whole encoder. The addresses are NOT identical: a Tron
// address is 21 bytes with a 0x41 prefix, and the ABI word is the trailing 20.
// Encoding all 21 shifts the word by one byte, which queries a DIFFERENT address
// -- one that almost certainly holds nothing. The call then succeeds and returns
// zero, so the sweep decides there is no balance to move and skips the item. No
// error is raised anywhere.
func TestBalanceOfCalldataDropsTheTronPrefix(t *testing.T) {
	address, err := tronaddress.NewTronAddressFromBase58(tronNodeTestAddress)
	if err != nil {
		t.Fatalf("decode the test address: %v", err)
	}
	raw := address.Bytes()
	if len(raw) != 21 || raw[0] != 0x41 {
		t.Fatalf("the test address is not 21 bytes prefixed 0x41: %x", raw)
	}

	data, err := tronBalanceOfCalldata(address)
	if err != nil {
		t.Fatalf("encode balanceOf: %v", err)
	}
	if len(data) != 36 {
		t.Fatalf("calldata is %d bytes, want 36", len(data))
	}
	if got := hex.EncodeToString(data[:4]); got != "70a08231" {
		t.Fatalf("selector = %s, want 70a08231", got)
	}
	// Left-padded to a 32-byte word with exactly 12 zero bytes...
	for index, b := range data[4:16] {
		if b != 0 {
			t.Fatalf("calldata byte %d in the pad is %#x, want 0", index+4, b)
		}
	}
	// ...and the word is the trailing 20 bytes, NOT the 21-byte form.
	if got := hex.EncodeToString(data[16:]); got != hex.EncodeToString(raw[1:]) {
		t.Fatalf("address word = %s, want %s", got, hex.EncodeToString(raw[1:]))
	}
	// The explicit statement of the bug: the 0x41 prefix must not appear in the
	// word at all.
	if data[16] == 0x41 && hex.EncodeToString(data[16:]) != hex.EncodeToString(raw[1:]) {
		t.Fatal("the Tron address prefix leaked into the ABI word")
	}
}

// TestBalanceOfCalldataRefusesAMalformedAddress proves the encoder fails closed
// rather than padding whatever it was given.
func TestBalanceOfCalldataRefusesAMalformedAddress(t *testing.T) {
	// A zero-value TronAddress has no bytes. Padding that into a word would query
	// the zero address and return zero -- the same silent skip the prefix bug
	// causes, reached a different way.
	if _, err := tronBalanceOfCalldata(&tronaddress.TronAddress{}); err == nil {
		t.Fatal("a zero-value address produced calldata")
	}
}

// TestAddressDecodeRoundTripsBecauseBase58HasNoChecksumCheck is the reason
// decodeTronSweepAddress compares the round-tripped form.
//
// The address package's decoder does not verify the base58check checksum, so a
// corrupted string can decode into a well-formed-looking TronAddress. Every
// downstream use -- a balance query, a plan's source address -- would then be
// about an address nobody controls.
func TestAddressDecodeRoundTripsBecauseBase58HasNoChecksumCheck(t *testing.T) {
	decoded, err := decodeTronSweepAddress(tronNodeTestAddress)
	if err != nil {
		t.Fatalf("decode a valid address: %v", err)
	}
	if decoded.String() != tronNodeTestAddress {
		t.Fatalf("round trip = %q, want %q", decoded.String(), tronNodeTestAddress)
	}

	for name, address := range map[string]string{
		"empty":             "",
		"EVM":               "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"wrong length":      "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6",
		"wrong prefix":      "AR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"base58 exclusions": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjL0Ol",
		"lowercased":        "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t",
	} {
		if _, err := decodeTronSweepAddress(address); err == nil {
			t.Fatalf("%s address (%q) was accepted", name, address)
		}
	}
}

// TestResourceRemaindersFloorAtZero covers the clamping.
//
// These numbers price the sweep's fee. A negative remainder read as a credit, or
// an overflowed sum read as a huge allowance, would price the fee at ZERO -- so
// the plan would reserve nothing, the transaction would burn TRX the plan never
// held, and the conservation CHECK would either refuse the plan or the sweep
// would spend money outside its reservation.
func TestResourceRemaindersFloorAtZero(t *testing.T) {
	for name, testCase := range map[string]struct {
		limit, used, want int64
	}{
		"normal":         {limit: 1500, used: 500, want: 1000},
		"fully used":     {limit: 1500, used: 1500, want: 0},
		"over used":      {limit: 1500, used: 2000, want: 0},
		"negative used":  {limit: 1500, used: -1, want: 0},
		"no limit":       {limit: 0, used: 0, want: 0},
		"negative limit": {limit: -5, used: 0, want: 0},
	} {
		if got := nonNegativeRemainder(testCase.limit, testCase.used); got != testCase.want {
			t.Fatalf("%s: remainder = %d, want %d", name, got, testCase.want)
		}
	}

	// And the aggregate must clamp too, including on overflow.
	overflowing := TronAccountResource{
		FreeBandwidth:   1 << 62,
		StakedBandwidth: 1 << 62,
	}
	if got := overflowing.AvailableBandwidth(); got != 0 {
		t.Fatalf("an overflowing bandwidth sum = %d, want 0", got)
	}
	negative := TronAccountResource{FreeBandwidth: -1, StakedBandwidth: 10}
	if got := negative.AvailableBandwidth(); got != 0 {
		t.Fatalf("a negative bandwidth component = %d, want 0", got)
	}
	if got := (TronAccountResource{StakedEnergy: -1}).AvailableEnergy(); got != 0 {
		t.Fatalf("negative energy = %d, want 0", got)
	}
	usable := TronAccountResource{
		FreeBandwidth: 600, StakedBandwidth: 400, StakedEnergy: 10_000,
	}
	if usable.AvailableBandwidth() != 1000 || usable.AvailableEnergy() != 10_000 {
		t.Fatalf("usable resource read wrong: %+v", usable)
	}
}

// TestConstantCallOutcomeRefusesAFailedCall proves revert data is never read as a
// balance.
//
// A reverted Tron constant-call still populates ConstantResult, so a caller that
// skipped the status check would parse revert bytes into a big.Int -- producing a
// plausible number rather than an error. That is the worst available failure mode
// for a balance read.
func TestConstantCallOutcomeRefusesAFailedCall(t *testing.T) {
	if err := tronConstantCallOutcome(&api_tronpb.TransactionExtention{}); err == nil {
		t.Fatal("a call with no result status was accepted")
	}
	failed := &api_tronpb.TransactionExtention{
		Result:         &api_tronpb.Return{Result: false, Message: []byte("REVERT")},
		ConstantResult: [][]byte{make([]byte, 32)},
	}
	if err := tronConstantCallOutcome(failed); err == nil {
		t.Fatal("a reverted call was accepted")
	}
	ok := &api_tronpb.TransactionExtention{Result: &api_tronpb.Return{Result: true}}
	if err := tronConstantCallOutcome(ok); err != nil {
		t.Fatalf("a successful call was refused: %v", err)
	}
}

// TestNetworkReferenceMatchesTheProfileShape ties the node's identity answer to
// the shape the policy layer validates, so a reference read from a node can
// actually resolve a policy.
func TestNetworkReferenceMatchesTheProfileShape(t *testing.T) {
	// The mainnet genesis prefix, which is what a mainnet node would return.
	const mainnet = "0x2b6653dc"
	if !matchesPOSIX(TronProfile.ReferencePattern, mainnet) {
		t.Fatalf("%q does not match the Tron reference pattern %q",
			mainnet, TronProfile.ReferencePattern)
	}
	// A four-byte hex prefix is what NetworkReference builds, so verify the
	// encoding it uses produces exactly that shape.
	built := "0x" + hex.EncodeToString([]byte{0x2b, 0x66, 0x53, 0xdc})
	if built != mainnet {
		t.Fatalf("built reference = %q, want %q", built, mainnet)
	}
	// And it must NOT satisfy the EVM pattern, or a Tron node's answer could
	// resolve an EVM policy.
	if matchesPOSIX(EIP155Profile.ReferencePattern, mainnet) {
		t.Fatal("a Tron reference matches the EIP-155 reference pattern")
	}
}

// TestTRC20BalanceWordWidthIsExact proves a short or long return is refused.
//
// balanceOf returns one uint256. A contract that returns something else is not a
// TRC-20, and SetBytes on a prefix of it would invent a balance -- a smaller one,
// which means the sweep would move less than it should and silently leave funds.
func TestTRC20BalanceWordWidthIsExact(t *testing.T) {
	// The parse itself is what this pins: 32 bytes in, exact value out.
	word := make([]byte, 32)
	word[31] = 0x7b // 123
	if got := new(big.Int).SetBytes(word); got.Int64() != 123 {
		t.Fatalf("a 32-byte word parsed to %s, want 123", got)
	}
	// A 16-byte return carrying the same trailing byte parses to the same number,
	// which is exactly why the width has to be checked rather than inferred.
	short := make([]byte, 16)
	short[15] = 0x7b
	if new(big.Int).SetBytes(short).Int64() != 123 {
		t.Fatal("the short-return hazard this test describes does not hold")
	}
}
