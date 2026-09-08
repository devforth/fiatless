package chains

import (
	"context"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/tokenmeta"

	"github.com/google/uuid"
)

type stubDescriber struct{ name string }

func (s stubDescriber) Describe(context.Context, string) (tokenmeta.Description, error) {
	return tokenmeta.Description{Name: s.name}, nil
}

// describerTestChain is a chain that may or may not describe tokens; a nil
// describers map is a chain whose node was never dialled.
type describerTestChain struct {
	ids        []uuid.UUID
	describers map[uuid.UUID]tokenmeta.Describer
}

func (c *describerTestChain) Name() string                       { return "describer-test" }
func (c *describerTestChain) Config() any                        { return c }
func (c *describerTestChain) ApplyProcessMode(config.Mode) error { return nil }
func (c *describerTestChain) BlockchainIDs() []uuid.UUID {
	return append([]uuid.UUID(nil), c.ids...)
}
func (c *describerTestChain) Init(Deps) (bool, error) { return true, nil }
func (c *describerTestChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	return c.describers
}

// TestCollectTokenDescribersKeepsOnlyRealDescribers: a chain without the
// provider, a provider that answers nil, a nil describer and a nil network id
// all contribute nothing; what remains is exactly the describers that can
// answer, under their own network.
func TestCollectTokenDescribersKeepsOnlyRealDescribers(t *testing.T) {
	tron, evm := uuid.New(), uuid.New()
	tronDescriber := stubDescriber{name: "tron"}
	collected := CollectTokenDescribers([]Chain{
		&publicCapabilityTestChain{ids: []uuid.UUID{uuid.New()}},
		&describerTestChain{ids: []uuid.UUID{uuid.New()}},
		&describerTestChain{ids: []uuid.UUID{tron}, describers: map[uuid.UUID]tokenmeta.Describer{
			tron:     tronDescriber,
			evm:      nil,
			uuid.Nil: stubDescriber{name: "nil-network"},
		}},
	})
	if len(collected) != 1 {
		t.Fatalf("collected %d describers, want 1: %v", len(collected), collected)
	}
	if got := collected[tron]; got != tronDescriber {
		t.Fatalf("describer for %s = %v, want %v", tron, got, tronDescriber)
	}
	if _, ok := collected[evm]; ok {
		t.Fatal("a nil describer was collected")
	}

	if got := CollectTokenDescribers(nil); len(got) != 0 {
		t.Fatalf("no chains collected %v", got)
	}
}
