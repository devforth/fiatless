package chains

import (
	"context"
	"testing"

	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/pkg/services/etherscan"
)

// boundaryStub is a non-nil BoundaryBlockClient. selectCanonicalTerminalVerifier
// only needs a client to construct the provider_boundary_block verifier; the
// gate decision under test is which verifier (if any) is selected, not any RPC.
type boundaryStub struct{}

func (boundaryStub) GetBlockByNumber(context.Context, int64, int64) (etherscan.BlockIdentity, error) {
	return etherscan.BlockIdentity{}, nil
}

func TestSelectCanonicalTerminalVerifier(t *testing.T) {
	client := boundaryStub{}

	t.Run("empty selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("", client)
		if err == nil || verifier != nil {
			t.Fatalf("empty verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("whitespace-only selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("   ", client)
		if err == nil || verifier != nil {
			t.Fatalf("blank verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("unknown selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("indexed_through_v9", client)
		if err == nil || verifier != nil {
			t.Fatalf("unknown verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("explicit provider_boundary_block opt-in is honored", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("provider_boundary_block", client)
		if err != nil {
			t.Fatalf("provider_boundary_block error = %v", err)
		}
		if verifier == nil || verifier.Name() == "" {
			t.Fatalf("provider_boundary_block verifier = %#v, want a named verifier", verifier)
		}
	})
}

var _ historyevm.BoundaryBlockClient = boundaryStub{}
