package chains

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

type boundaryStub struct{}

func (boundaryStub) GetBlockByNumber(context.Context, int64, int64) (etherscan.BlockIdentity, error) {
	return etherscan.BlockIdentity{}, nil
}

// An account nothing ever touched, at the one block it knows.
type untouchedNode struct{ header *types.Header }

func (n untouchedNode) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return n.header, nil
}

func (untouchedNode) CallContext(_ context.Context, result any, method string, _ ...any) error {
	nonce, ok := result.(*hexutil.Uint64)
	if !ok || method != "eth_getTransactionCount" {
		return fmt.Errorf("unexpected %s", method)
	}
	*nonce = 0
	return nil
}

func (untouchedNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	return new(big.Int), nil
}

func (untouchedNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int), nil
}

func (untouchedNode) CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	return []byte{}, nil
}

func TestSelectCanonicalTerminalVerifier(t *testing.T) {
	client := boundaryStub{}
	node := untouchedNode{header: &types.Header{Number: big.NewInt(1_000), Extra: []byte("boundary")}}

	t.Run("empty selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("", client, node, nil, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("empty verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("whitespace-only selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("   ", client, node, nil, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("blank verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("unknown selection is refused", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier("indexed_through_v9", client, node, nil, config.ModeTestnet)
		if err == nil || verifier != nil {
			t.Fatalf("unknown verifier = %v, %v; want refusal", verifier, err)
		}
	})

	t.Run("explicit provider_boundary_block opt-in is honored off mainnet", func(t *testing.T) {
		verifier, err := selectCanonicalTerminalVerifier(
			"provider_boundary_block", client, node, nil, config.ModeTestnet)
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
			"provider_boundary_block", client, node, nil, config.ModeMainnet)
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

	// Certification itself is proved end to end by TestMainnetEVMCertifiesAFreshWalletFromItsOwnNode.
	t.Run("node_state is selected on mainnet and testnet and never refuses as unprovable", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
			verifier, err := selectCanonicalTerminalVerifier("node_state", client, node, db, mode)
			if err != nil || verifier == nil || verifier.Name() != historyevm.TerminalVerifierNodeState {
				t.Fatalf("%s node_state = %v, %v", mode, verifier, err)
			}
			probe := boundaryProbe()
			probe.FrozenBlockHash = strings.ToLower(node.header.Hash().Hex())
			floor := probe.FrozenPosition
			native := chainevm.Asset{ChainAssetID: uuid.New(), Decimals: 18}
			probe.WalletID, probe.Address, probe.FloorPosition = uuid.New(), "0x"+strings.Repeat("7", 40), &floor
			probe.Assets = historyevm.AssetSnapshot{Revision: 1, Native: &native}
			if _, err := verifier.VerifyTerminal(context.Background(), probe); errors.Is(
				err, historyevm.ErrTerminalCoverageUnprovable) {
				t.Fatalf("%s node_state refused a named wallet as unprovable: %v", mode, err)
			}
		}
		if _, err := selectCanonicalTerminalVerifier(
			"node_state", client, node, nil, config.ModeMainnet); err == nil {
			t.Fatal("node_state composed without the ledger it compares the node against")
		}
	})
}

// R19B DOC-6: the reference tells a mainnet operator what provider_boundary_block meets, in the order the code meets
// it (the node_state refusal below, then the unprovable history with a key): adding a key is no fix.
func TestTheReferenceNamesWhatProviderBoundaryBlockMeetsOnMainnetInOrder(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "deploy", "production", "production.env.reference"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	end := max(strings.Index(text, "\nEVM_CANONICAL_TERMINAL_VERIFIER="), 0)
	block := text[strings.LastIndex(text[:end], "\n\n")+1 : end]
	refusal := strings.Index(block, "'set\n# EVM_CANONICAL_TERMINAL_VERIFIER=node_state'")
	unprovable := strings.Index(block, "history_evm_terminal_coverage_unprovable")
	if end == 0 || refusal < 0 || unprovable < refusal || !strings.Contains(block[unprovable:], "Set\n# node_state instead") {
		t.Fatalf("the EVM_CANONICAL_TERMINAL_VERIFIER comment does not name the node_state refusal, then the "+
			"unprovable history, then node_state:\n%s", block)
	}
}

// The deciding refusal first: no key would let provider_boundary_block complete mainnet history, so mainnet names
// node_state rather than asking for the key.
func TestMainnetNamesNodeStateBeforeAnyEtherscanKey(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	mnemonic := freshTestMnemonic(t)
	address, path := mainnetTreasuryOf(t, mnemonic, ethereum)
	seedBuiltinEVMSignerBinding(t, owner, ethereum, ethereumEnvSignerProfile, address, path)
	chain := loadEVMChain(t, runtimeRoleDB(t, owner), evmCompositionNodeFor(t, 1), map[string]string{
		"ETHEREUM_WALLET_MNEMONIC": mnemonic, "EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
		"ETHERSCAN_API_KEY": "", "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": "64",
	}, config.ModeMainnet)
	t.Cleanup(func() { _ = chain.Close() })
	if err := chain.Provision(context.Background()); !errors.Is(err, errNoEVMNetworkRemains) {
		t.Fatalf("mainnet provider_boundary_block without a key = %v, want no network left to compose", err)
	}
	failure := leftOutFailure(chain, ethereum)
	if failure == nil || !strings.Contains(failure.Error(), "set EVM_CANONICAL_TERMINAL_VERIFIER=node_state") ||
		!strings.Contains(failure.Error(), "recreate the api") || strings.Contains(failure.Error(), "Etherscan API key") {
		t.Fatalf("mainnet left Ethereum out with %v, want node_state named first, not the Etherscan key", failure)
	}
}

// Only node_state drops the key; a verifier that asks Etherscan still refuses to compose without one.
func TestAnEtherscanVerifierStillNeedsItsKey(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := loadEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block", "ETHERSCAN_API_KEY": "",
	}, config.ModeTestnet)
	// Each network is left out on its own refusal; with none left the chain fails.
	if err := chain.Provision(context.Background()); !errors.Is(err, errNoEVMNetworkRemains) {
		t.Fatalf("provider_boundary_block without a key = %v, want no network left to compose", err)
	}
	failures := chain.NetworkFailures()
	if len(failures) == 0 {
		t.Fatal("provider_boundary_block without a key left out no network")
	}
	for _, failure := range failures {
		if !strings.Contains(failure.Error(), "requires an Etherscan API key") {
			t.Fatalf("provider_boundary_block without a key left a network out for %v, want the key refusal", failure)
		}
	}
}

// The verifier is chosen first: one left empty or misspelled is named, not refused as a missing Etherscan key.
func TestATerminalVerifierLeftEmptyIsNamedBeforeAnyIndexerKey(t *testing.T) {
	t.Parallel()
	for verifier, want := range map[string]string{
		"":           "EVM_CANONICAL_TERMINAL_VERIFIER is empty",
		"node-state": `EVM_CANONICAL_TERMINAL_VERIFIER names no verifier`,
	} {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain := loadEVMChain(t, db, evmCompositionNode(t), map[string]string{
			"EVM_CANONICAL_TERMINAL_VERIFIER": verifier, "ETHERSCAN_API_KEY": "",
		}, config.ModeTestnet)
		if err := chain.Provision(context.Background()); !errors.Is(err, errNoEVMNetworkRemains) {
			t.Fatalf("verifier %q: %v, want no network left to compose", verifier, err)
		}
		failures := chain.NetworkFailures()
		if len(failures) != 1 || !strings.Contains(failures[0].Error(), want) ||
			!strings.Contains(failures[0].Error(), "set EVM_CANONICAL_TERMINAL_VERIFIER=node_state") ||
			!strings.Contains(failures[0].Error(), "recreate the api with the new environment") {
			t.Fatalf("verifier %q left the network out for %v, want %q and the next step", verifier, failures, want)
		}
	}
}

// Well-formed, so a refusal is the verifier's own decision, not request validation.
func boundaryProbe() historyevm.TerminalVerificationRequest {
	return historyevm.TerminalVerificationRequest{
		BlockchainID: uuid.New(), ChainID: 11155111, Provider: "etherscan",
		Stream: historyevm.StreamTxList, FrozenPosition: 1_000,
		FrozenBlockHash: "0x" + strings.Repeat("ab", 32), AllowlistRevision: 1,
	}
}

var (
	_ historyevm.BoundaryBlockClient = boundaryStub{}
	_ historyevm.NodeStateReader     = untouchedNode{}
)
