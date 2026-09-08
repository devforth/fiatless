package chains

import (
	"maps"
	"testing"

	"github.com/google/uuid"
)

// revisionTestChain reports live revisions for the networks it names; a nil
// map is a chain whose scanner adopts nothing in-process.
type revisionTestChain struct {
	describerTestChain
	revisions map[uuid.UUID]func() int64
}

func (c *revisionTestChain) LiveRevisions() map[uuid.UUID]func() int64 { return c.revisions }

// TestCollectLiveRevisionsKeepsOnlyRealReporters: a chain without the
// provider, a provider that answers nil, a nil reporter and a nil network id
// all contribute nothing; what remains is exactly the reporters that can
// answer, under their own network.
func TestCollectLiveRevisionsKeepsOnlyRealReporters(t *testing.T) {
	tron, evm := uuid.New(), uuid.New()
	seven := func() int64 { return 7 }
	collected := CollectLiveRevisions([]Chain{
		&publicCapabilityTestChain{ids: []uuid.UUID{uuid.New()}},
		&revisionTestChain{},
		&revisionTestChain{revisions: map[uuid.UUID]func() int64{
			tron:     seven,
			evm:      nil,
			uuid.Nil: seven,
		}},
	})
	if len(collected) != 1 {
		t.Fatalf("collected %d reporters, want 1", len(collected))
	}
	if got := collected[tron]; got == nil {
		t.Fatalf("no reporter collected for %s", tron)
	} else if answered := got(); answered != 7 {
		t.Fatalf("reporter for %s answers %d, want 7", tron, answered)
	}
	if _, ok := collected[evm]; ok {
		t.Fatal("a nil reporter was collected")
	}
	if got := CollectLiveRevisions(nil); len(got) != 0 {
		t.Fatalf("no chains collected %v", got)
	}
}

// TestEveryChainAdoptsAndOnlyContractChainsDescribe pins which chains the
// console can serve. Every scanner follows the checkpoint's revision, so
// every chain must report it, or its admissions answer pending_restart
// forever; a describer exists only where a token is a contract to ask (EVM,
// Tron) or a mint to read (Solana). Before Init and Provision each answers
// nothing, which is what the alternate composition roots see.
func TestEveryChainAdoptsAndOnlyContractChainsDescribe(t *testing.T) {
	described := map[string]bool{}
	for _, chain := range All() {
		provider, ok := chain.(LiveRevisionProvider)
		if !ok {
			t.Fatalf("%s reports no live revisions: every console admission on it would say restart", chain.Name())
		}
		if got := provider.LiveRevisions(); len(got) != 0 {
			t.Fatalf("%s reports live revisions before provisioning: %v", chain.Name(), got)
		}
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
