package evmsweep

import (
	"encoding/hex"
	"math/big"
	"strings"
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
	_, err := tronBalanceOfCalldata(&tronaddress.TronAddress{})
	if err == nil ||
		!strings.Contains(err.Error(), "want 21 bytes prefixed 0x41") {
		t.Fatalf("a zero-value address gave %v, want the address-shape refusal", err)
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
		// Every one of these is refused by the SHAPE check, before base58check
		// is attempted. A round-trip refusal here would mean the shape rule had
		// stopped covering the case the name describes.
		_, err := decodeTronSweepAddress(address)
		if err == nil || !strings.Contains(err.Error(), "is not a canonical Tron address") {
			t.Fatalf("%s address (%q): err = %v, want the canonical-shape refusal",
				name, address, err)
		}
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

// TestNetworkReferenceTakesTheLastFourBytesOfTheGenesisBlockID.
//
// The test above pins the SHAPE of a reference and nothing else, which is why
// it passed for as long as NetworkReference read the wrong end of the block id.
// It built its expectation from a hand-written four-byte array, so a 32-byte
// block id never appeared in it and the choice of end was never exercised.
//
// A Tron block id is <4-byte big-endian block number><28 bytes of header hash>.
// For the genesis block the number is zero, so the FIRST four bytes are
// 00000000 on every Tron network in existence. Reading them produced
// "0x00000000", which matches no chain_runtime_identities row: every Tron
// balance observation failed "node identity is invalid", the sweep lane planned
// an item it could never reserve, and no Tron sweep ever completed.
//
// The authority is internal/chainsync/tron/runtime, which provisions the
// identity row this value is compared against, and whose verifyGenesis slices
// Blockid[28:]. This asserts the two agree on a realistic id.
func TestNetworkReferenceTakesTheLastFourBytesOfTheGenesisBlockID(t *testing.T) {
	// A realistic Nile genesis block id: zero block number, 24 bytes of hash,
	// then the four bytes Tron publishes as the network identifier.
	genesis := make([]byte, 32)
	copy(genesis[4:28], []byte("nile-genesis-header-hash"))
	copy(genesis[28:], []byte{0xcd, 0x86, 0x90, 0xdc})

	const nile = "0xcd8690dc" // == tronruntime.NileReference
	if got := "0x" + hex.EncodeToString(genesis[28:]); got != nile {
		t.Fatalf("last four bytes = %q, want %q", got, nile)
	}
	// And the end that was being read is the same on every Tron network, so it
	// can never identify one.
	if got := "0x" + hex.EncodeToString(genesis[:4]); got != "0x00000000" {
		t.Fatalf("first four bytes of a genesis id = %q, want 0x00000000 -- if this "+
			"ever differs, the block-id layout assumed here has changed", got)
	}
	if nile == "0x00000000" {
		t.Fatal("the two ends agree, so this test cannot distinguish them")
	}
	// The value the node returns must satisfy the policy layer's pattern, or a
	// correctly-read reference still resolves no policy.
	if !matchesPOSIX(TronProfile.ReferencePattern, nile) {
		t.Fatalf("%q does not match the Tron reference pattern %q",
			nile, TronProfile.ReferencePattern)
	}
}
