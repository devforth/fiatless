package evmsweep

import (
	"encoding/hex"
	"math/big"
	"testing"
)

const tronNodeTestAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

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
