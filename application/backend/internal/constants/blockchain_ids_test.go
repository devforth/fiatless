package constants

import (
	"fmt"
	"strings"
	"testing"
)

// A network the code does not know is refused, never answered with mainnet's id.
func TestAnUnknownNetworkIsNeverMainnet(t *testing.T) {
	for name, get := range map[string]func() any{
		"Ethereum": func() any { return GetEthereumBlockchainID("goerli") },
		"Tron":     func() any { return GetTronBlockchainID("shasta") },
		"BSC":      func() any { return GetBSCBlockchainID("chapel") },
		"Bitcoin":  func() any { return GetBitcoinBlockchainID("testnet3") },
		"Solana":   func() any { return GetSolanaBlockchainID("testnet") },
		"XRPL":     func() any { return GetXRPLBlockchainID("devnet") },
	} {
		func() {
			defer func() {
				if recovered := recover(); recovered == nil || !strings.Contains(fmt.Sprint(recovered), "unknown network") {
					t.Errorf("%s: an unknown network was not refused by name: %v", name, recovered)
				}
			}()
			t.Errorf("%s: an unknown network answered %v", name, get())
		}()
	}
}
