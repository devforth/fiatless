package chains

import (
	"maps"
	"testing"
)

func TestOnlyContractChainsDescribeTokens(t *testing.T) {
	t.Parallel()
	described := map[string]bool{}
	for _, chain := range All() {
		describer, ok := chain.(TokenDescriberProvider)
		if !ok {
			continue
		}
		described[chain.Name()] = true
		if got := describer.TokenDescribers(); len(got) != 0 {
			t.Fatalf("%s offers token describers before Init: %v", chain.Name(), got)
		}
	}
	want := map[string]bool{"EVM (Ethereum/BSC)": true, "Tron": true, "Solana": true}
	if !maps.Equal(described, want) {
		t.Fatalf("chains with a token describer = %v, want %v", described, want)
	}
}
