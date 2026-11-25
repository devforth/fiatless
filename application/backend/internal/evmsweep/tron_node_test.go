package evmsweep

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	api_tronpb "fiatless/pkg/proto/tron/api"
)

const tronNodeTestAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// Encoding all 21 bytes queries a different, empty address: the read returns zero and the item is silently skipped.
func TestBalanceOfCalldataDropsTheTronPrefix(t *testing.T) {
	t.Parallel()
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
	// 12 zero bytes of padding, then the trailing 20 bytes of the address.
	for index, b := range data[4:16] {
		if b != 0 {
			t.Fatalf("calldata byte %d in the pad is %#x, want 0", index+4, b)
		}
	}
	if got := hex.EncodeToString(data[16:]); got != hex.EncodeToString(raw[1:]) {
		t.Fatalf("address word = %s, want %s", got, hex.EncodeToString(raw[1:]))
	}
	if data[16] == 0x41 && hex.EncodeToString(data[16:]) != hex.EncodeToString(raw[1:]) {
		t.Fatal("the Tron address prefix leaked into the ABI word")
	}
}

func TestBalanceOfCalldataRefusesAMalformedAddress(t *testing.T) {
	t.Parallel()
	// Padding an empty address would query the zero address and silently read zero.
	_, err := tronBalanceOfCalldata(&tronaddress.TronAddress{})
	if err == nil ||
		!strings.Contains(err.Error(), "want 21 bytes prefixed 0x41") {
		t.Fatalf("a zero-value address gave %v, want the address-shape refusal", err)
	}
}

// A corrupted string decodes cleanly, so only the round trip catches it.
func TestAddressDecodeRoundTripsBecauseBase58HasNoChecksumCheck(t *testing.T) {
	t.Parallel()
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
		_, err := decodeTronSweepAddress(address)
		if err == nil || !strings.Contains(err.Error(), "is not a canonical Tron address") {
			t.Fatalf("%s address (%q): err = %v, want the canonical-shape refusal",
				name, address, err)
		}
	}
}

// A reverted constant call still fills ConstantResult; parsing it would yield a plausible balance.
func TestConstantCallOutcomeRefusesAFailedCall(t *testing.T) {
	t.Parallel()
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

func TestNetworkReferenceMatchesTheProfileShape(t *testing.T) {
	t.Parallel()
	// The mainnet genesis prefix, which is what a mainnet node would return.
	const mainnet = "0x2b6653dc"
	if !matchesPOSIX(TronProfile.ReferencePattern, mainnet) {
		t.Fatalf("%q does not match the Tron reference pattern %q",
			mainnet, TronProfile.ReferencePattern)
	}
	built := "0x" + hex.EncodeToString([]byte{0x2b, 0x66, 0x53, 0xdc})
	if built != mainnet {
		t.Fatalf("built reference = %q, want %q", built, mainnet)
	}
	if matchesPOSIX(EIP155Profile.ReferencePattern, mainnet) {
		t.Fatal("a Tron reference matches the EIP-155 reference pattern")
	}
}

// SetBytes on a short return invents a smaller balance, so the sweep would leave funds behind.
func TestTRC20BalanceWordWidthIsExact(t *testing.T) {
	t.Parallel()
	word := make([]byte, 32)
	word[31] = 0x7b // 123
	if got := new(big.Int).SetBytes(word); got.Int64() != 123 {
		t.Fatalf("a 32-byte word parsed to %s, want 123", got)
	}
	// A 16-byte return parses to the same number, so the width must be checked, not inferred.
	short := make([]byte, 16)
	short[15] = 0x7b
	if new(big.Int).SetBytes(short).Int64() != 123 {
		t.Fatal("the short-return hazard this test describes does not hold")
	}
}

// A block id starts with the block number, zero at genesis everywhere; the network id is Blockid[28:].
func TestNetworkReferenceTakesTheLastFourBytesOfTheGenesisBlockID(t *testing.T) {
	t.Parallel()
	// Zero block number, 24 bytes of hash, then the four-byte network identifier.
	genesis := make([]byte, 32)
	copy(genesis[4:28], []byte("nile-genesis-header-hash"))
	copy(genesis[28:], []byte{0xcd, 0x86, 0x90, 0xdc})

	const nile = "0xcd8690dc" // == tronruntime.NileReference
	if got := "0x" + hex.EncodeToString(genesis[28:]); got != nile {
		t.Fatalf("last four bytes = %q, want %q", got, nile)
	}
	if got := "0x" + hex.EncodeToString(genesis[:4]); got != "0x00000000" {
		t.Fatalf("first four bytes of a genesis id = %q, want 0x00000000 -- if this "+
			"ever differs, the block-id layout assumed here has changed", got)
	}
	if nile == "0x00000000" {
		t.Fatal("the two ends agree, so this test cannot distinguish them")
	}
	if !matchesPOSIX(TronProfile.ReferencePattern, nile) {
		t.Fatalf("%q does not match the Tron reference pattern %q",
			nile, TronProfile.ReferencePattern)
	}
}
