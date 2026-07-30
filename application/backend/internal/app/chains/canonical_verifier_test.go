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
		// It must actually certify off mainnet, or the mainnet assertion below is
		// satisfied by a verifier that refuses everywhere and proves nothing about
		// the mainnet gate.
		if _, err := verifier.VerifyTerminal(context.Background(), boundaryProbe()); err != nil &&
			errors.Is(err, historyevm.ErrTerminalCoverageUnprovable) {
			t.Fatalf("the testnet verifier refuses as unprovable: %v", err)
		}
	})

	// THE MAINNET GATE. provider_boundary_block proves the provider can serve the
	// frozen boundary block; completion asserts the account and logs index is
	// COMPLETE through it. Nothing ever re-runs a completed wallet, so a deposit
	// the index omitted is missed permanently rather than late.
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
		// The operator has to be able to tell WHICH of their choices cannot answer.
		if !strings.Contains(err.Error(), "provider_boundary_block") {
			t.Fatalf("the refusal does not name the selected verifier: %v", err)
		}
	})
}

// boundaryProbe is a well-formed request, so a refusal below is the verifier's
// own decision rather than request validation rejecting the fixture.
func boundaryProbe() historyevm.TerminalVerificationRequest {
	return historyevm.TerminalVerificationRequest{
		BlockchainID: uuid.New(), ChainID: 11155111, Provider: "etherscan",
		Stream: historyevm.StreamTxList, FrozenPosition: 1_000,
		FrozenBlockHash: "0x" + strings.Repeat("ab", 32), AllowlistRevision: 1,
	}
}

var _ historyevm.BoundaryBlockClient = boundaryStub{}
