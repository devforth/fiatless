package chains

import (
	"maps"
	"testing"

	"github.com/google/uuid"
)

type revisionTestChain struct {
	describerTestChain
	revisions map[uuid.UUID]func() int64
}

func (c *revisionTestChain) LiveRevisions() map[uuid.UUID]func() int64 { return c.revisions }

func TestCollectLiveRevisionsKeepsOnlyRealReporters(t *testing.T) {
	t.Parallel()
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

func TestEveryChainAdoptsAndOnlyContractChainsDescribe(t *testing.T) {
	t.Parallel()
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
