package chains

import (
	"context"
	"errors"
	"strings"
	"testing"

	"fiatless/internal/config"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
)

type boundaryStub struct{}

func (boundaryStub) GetBlockByNumber(context.Context, int64, int64) (etherscan.BlockIdentity, error) {
	return etherscan.BlockIdentity{}, nil
}

func TestSelectCanonicalTerminalVerifier(t *testing.T) {
	client := boundaryStub{}

	t.Run("empty selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("", client, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("empty verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("whitespace-only selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("   ", client, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("blank verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("unknown selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("indexed_through_v9", client, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("unknown verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("explicit provider_boundary_block opt-in is honored off mainnet", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier(
			"provider_boundary_block", client, config.ModeTestnet)
		if err != nil {
			t.Fatalf("provider_boundary_block error = %v", err)
		}
		if verifier == nil || verifier.Name() == "" {
			t.Fatalf("provider_boundary_block verifier = %#v, want a named verifier", verifier)
		}
		// Anti-vacuity: a verifier that refuses everywhere would satisfy the mainnet assertion below.
		if _, err := verifier.VerifyTerminal(context.Background(), boundaryProbe()); err != nil &&
			errors.Is(err, historyevm.ErrTerminalCoverageUnprovable) {
			t.Fatalf("the testnet verifier refuses as unprovable: %v", err)
		}
	})

	t.Run("provider_boundary_block cannot certify mainnet completion", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier(
			"provider_boundary_block", client, config.ModeMainnet)
		if err != nil {
			t.Fatalf("mainnet selection error = %v", err)
		}
		if verifier == nil {
			t.Fatal("mainnet composed no verifier at all; the chain would refuse to " +
				"start rather than run deposit-only with unproven history")
		}
		_, err = verifier.VerifyTerminal(context.Background(), boundaryProbe())
		if !errors.Is(err, historyevm.ErrTerminalCoverageUnprovable) {
			t.Fatalf("mainnet terminal verification = %v, want ErrTerminalCoverageUnprovable", err)
		}
		if !strings.Contains(err.Error(), "provider_boundary_block") {
			t.Fatalf("the refusal does not name the selected verifier: %v", err)
		}
	})
}

// Well-formed, so a refusal is the verifier's own decision, not request validation.
func boundaryProbe() historyevm.TerminalVerificationRequest {
	return historyevm.TerminalVerificationRequest{
		BlockchainID: uuid.New(), ChainID: 11155111, Provider: "etherscan",
		Stream: historyevm.StreamTxList, FrozenPosition: 1_000,
		FrozenBlockHash: "0x" + strings.Repeat("ab", 32), AllowlistRevision: 1,
	}
}

var _ historyevm.BoundaryBlockClient = boundaryStub{}
