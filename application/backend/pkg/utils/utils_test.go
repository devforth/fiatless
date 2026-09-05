package utils

import (
	"encoding/hex"
	"testing"
)

// The ERC-20 transfer selector is Keccak-256 (Ethereum's pre-standard padding),
// not FIPS-202 SHA3-256, which would give 0xd2a6d... instead.
func TestGetFunctionSelectorIsKeccak256(t *testing.T) {
	if got := hex.EncodeToString(GetFunctionSelector("transfer(address,uint256)")); got != "a9059cbb" {
		t.Fatalf("selector = %s, want a9059cbb", got)
	}
}
