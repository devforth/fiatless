package chains

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/bitcoinoutbound"
	"fiatless/internal/bitcoinutxo"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/chainsync/provisioning"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
	"fiatless/pkg/utils"
)

// This file IS the adversarial admission matrix that docs/V1-DEFINITION-OF-DONE.md
// names — adversarialAdmissionMatrix() below is the artefact, and
// TestTheAdversarialAdmissionMatrixAdmitsEveryPublishedCapability and
// TestTheAdversarialAdmissionMatrixOnMainnet are the two runs of it.
//
// The name lives here rather than only in the goal document on purpose: a
// criterion whose subject exists solely in the document asserting the criterion
// cannot be checked against anything.
//
// What makes it adversarial is that every cell is asserted in BOTH directions.
// A capability gate that can never open is indistinguishable from one that is
// merely closed today — the failure this codebase has shipped most often — so
// each family is driven through the states a replica can actually be in, and the
// ADMITTED direction is asserted first and for every family.

// admissionProjectID is the default project migration 8 seeds. Every public API
// command is project-scoped.
var admissionProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// admissionRevision is the allowlist revision seedAdmissionNetwork writes on
// both the revision row and the asset state. The capability must name the same
// one: a process pinned to any other revision cannot decode the asset, and the
// store refuses it — which is what asset_revision_pin_test.go proves against a
// real Provision.
const admissionRevision = int64(1)

// admissionChain is one chain module's static identity (network, address
// family, a valid destination on each network), plus the closures that drive it
// through the states a replica can actually be in.
//
// # SCOPE, stated because the goal document is strict about it
//
// composed, depositOnly, bare and mainnet are produced by the real
// envconfig -> Init -> Provision sequence a deployment runs, reusing the
// fixtures established for all five families in this package: loadTronChain /
// provisionTronChain (tron_real_provision_test.go), loadSolanaChain /
// provisionSolanaChain (real_provision_composition_test.go), loadXRPLChain /
// provisionedXRPLChain (asset_revision_pin_test.go), loadEVMChain /
// provisionEVMChain (evm_real_provision_test.go) and newBitcoinContainmentChain
// (bitcoin_mainnet_containment_test.go). Nothing is injected: a fake node
// answers the RPCs a real one would, and Provision decides for itself what it
// composes.
//
// bare is the one arm a live replica cannot present. It comes from calling that
// same Provision with canonical explicitly disabled, which fails closed before
// composing anything — exactly as each module's own Provision doc says it must —
// and internal/app/app.go:172 aborts startup the moment any chain's Provision
// returns an error, before the router or the public API store is ever built. So
// no running process hands this exact chain object to the store; what bare
// proves instead is that the store's OWN intersection still fails closed if it
// is ever handed one anyway — defence in depth for a state a correct
// composition root never reaches. Its refusal is told apart from "no such asset"
// (requireRuntimeRefusal insists on that) only because composed's real
// Provision, moments earlier on this same database, already activated the asset
// bare is refusing.
//
// composed is additionally still a struct literal for Solana, and chainCode,
// network and decimals stay populated for every family in the matrix:
// they back published_asset_listing_test.go's Solana listing fixture, which
// reads adversarialAdmissionMatrix()'s "solana" entry directly, predates this
// conversion, and is out of its scope.
type admissionChain struct {
	name        string
	chainCode   string
	network     models.BlockchainNetwork
	networkID   uuid.UUID
	decimals    int
	addressType string
	// destination is a valid address on this chain's TEST network, and
	// mainnetDestination one on its main network. Both are canonicalized by
	// withdrawaldestination, so a wrong one fails as an invalid destination
	// rather than as a capability refusal — which would pass an "it was refused"
	// assertion while proving nothing about the capability.
	destination        string
	mainnetDestination string

	// mainnetNetworkID is the network the same module composes with MODE=mainnet.
	// It is a different row from networkID, with its own assets and its own
	// capability set: that difference is the whole point of the mainnet run.
	mainnetNetworkID uuid.UUID

	// composed is read only by published_asset_listing_test.go's Solana
	// fixture; see the SCOPE note above. The matrix below uses provision.
	composed Chain

	// provision drives a real envconfig -> Init -> Provision sequence against the
	// given, already seedBuiltinBindingNetworks-seeded database, and returns the
	// composed, deposit-only and bare chain objects that sequence actually
	// produces, in that order — so bare's Provision call runs after composed's
	// has already activated the native asset it refuses against.
	//
	// A nil bare means this family cannot present one at all; the family's own
	// comment says why.
	provision func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain)

	// mainnet runs the same sequence with MODE=mainnet, including whatever
	// audited operator step that mode requires before Provision will proceed.
	// nil means no mainnet arm exists yet and the family's comment says what
	// blocks it.
	mainnet func(t *testing.T, db *gorm.DB) Chain
}

// adversarialAdmissionMatrix is the artefact this file's header describes: one
// row per canonical chain family, each row carrying the real compositions its
// capabilities are asserted against.
func adversarialAdmissionMatrix() []admissionChain {
	testnet := config.ModeTestnet
	return []admissionChain{
		{
			name: "tron", chainCode: "tron",
			network:   models.BlockchainNetwork(models.TronTestnetNile),
			networkID: constants.GetTronBlockchainID(models.TronTestnetNile),
			decimals:  6, addressType: "tron_base58check",
			// Base58Check is network-independent on Tron, so the same address is
			// valid on Nile and on mainnet.
			destination:        "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
			mainnetDestination: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
			mainnetNetworkID:   constants.GetTronBlockchainID(models.TronMainnet),
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := startTronCompositionNode(t, tronruntime.NileReference)
				composedChain, err := provisionTronChain(t, db, node, map[string]string{"TRON_OUTBOUND_ENABLED": "true"})
				if err != nil {
					t.Fatalf("provision composed Tron: %v", err)
				}
				depositOnlyChain, err := provisionTronChain(t, db, node, nil)
				if err != nil {
					t.Fatalf("provision deposit-only Tron: %v", err)
				}
				bareChain, err := provisionTronChain(t, db, node, map[string]string{"TRON_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, err, "TRON_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				node := startTronCompositionNode(t, tronruntime.MainnetReference)
				// Mainnet refuses to seed an immutable confirmation policy no
				// operator restated. That approval is part of the audited mainnet
				// step, exactly like the custody binding below.
				chain := loadTronChain(t, db, node, map[string]string{
					"TRON_CANONICAL_CONFIRMATIONS_APPROVED": "25",
				}, config.ModeMainnet)
				seedSignerBinding(t, db, constants.GetTronBlockchainID(models.TronMainnet),
					chain)
				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("provision mainnet deposit-only Tron: %v", err)
				}
				return chain
			},
		},
		{
			name: "solana", chainCode: "solana",
			network:   models.BlockchainNetwork(models.SolanaDevnet),
			networkID: constants.GetSolanaBlockchainID(models.SolanaDevnet),
			decimals:  9, addressType: "solana_base58",
			// An ed25519 pubkey is the same on every cluster.
			destination:        "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
			mainnetDestination: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
			mainnetNetworkID:   constants.GetSolanaBlockchainID(models.SolanaMainnet),
			// Kept as a struct literal: published_asset_listing_test.go's Solana
			// listing fixture reads this field directly. See admissionChain's SCOPE
			// note above.
			composed: &solanaChain{
				cfg: solanaConfig{Mode: testnet}, bundle: &solanaruntime.Bundle{},
				withdrawalWorker: &solanaoutbound.Worker{},
				assetRevision:    admissionRevision,
			},
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := solanaCompositionNode(t)
				composedChain, err := provisionSolanaChain(t, db, node, map[string]string{"SOLANA_OUTBOUND_ENABLED": "true"})
				if err != nil {
					t.Fatalf("provision composed Solana: %v", err)
				}
				depositOnlyChain, err := provisionSolanaChain(t, db, node, nil)
				if err != nil {
					t.Fatalf("provision deposit-only Solana: %v", err)
				}
				bareChain, err := provisionSolanaChain(t, db, node, map[string]string{"SOLANA_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, err, "SOLANA_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				chain := loadSolanaChain(t, db, solanaMainnetCompositionNode(t), nil, config.ModeMainnet)
				seedSignerBinding(t, db, constants.GetSolanaBlockchainID(models.SolanaMainnet),
					chain)
				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("provision mainnet deposit-only Solana: %v", err)
				}
				return chain
			},
		},
		{
			name: "xrpl", chainCode: "xrpl",
			network:   models.BlockchainNetwork(models.XRPLTestnet),
			networkID: constants.GetXRPLBlockchainID(models.XRPLTestnet),
			decimals:  6, addressType: "xrpl_classic",
			// A classic address encodes an account id, not a network.
			destination:        "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			mainnetDestination: "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn",
			mainnetNetworkID:   constants.GetXRPLBlockchainID(models.XRPLMainnet),
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				// XRPL_OUTBOUND_ENABLED defaults to "true" in loadXRPLChain's own
				// environment map (unlike the other families' outbound flags),
				// so composed needs no override and depositOnly needs an explicit one.
				node := xrplSweepTestNode(t)
				composedChain := provisionedXRPLChain(t, db, node, nil)
				depositOnlyChain := provisionedXRPLChain(t, db, node, map[string]string{"XRPL_OUTBOUND_ENABLED": "false"})
				bareChain := &xrplChain{}
				loadXRPLChain(t, bareChain, db, node,
					map[string]string{"XRPL_CANONICAL_ENABLED": "false"}, config.ModeTestnet)
				requireCanonicalDisabledRefusal(t, bareChain.Provision(context.Background()), "XRPL_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				chain := &xrplChain{}
				loadXRPLChain(t, chain, db, xrplMainnetCompositionNode(t),
					map[string]string{"XRPL_OUTBOUND_ENABLED": "false"}, config.ModeMainnet)
				seedSignerBinding(t, db, constants.GetXRPLBlockchainID(models.XRPLMainnet),
					chain)
				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("provision mainnet deposit-only XRPL: %v", err)
				}
				return chain
			},
		},
		{
			name: "bitcoin", chainCode: "bitcoin",
			network:   models.BlockchainNetwork(models.BitcoinSignet),
			networkID: constants.GetBitcoinBlockchainID(models.BitcoinSignet),
			decimals:  8, addressType: "p2tr",
			// Bech32 carries a human-readable network prefix, so this is the one
			// family whose two destinations genuinely differ.
			destination:        "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
			mainnetDestination: "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4",
			mainnetNetworkID:   constants.GetBitcoinBlockchainID(models.BitcoinMainnet),
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
				composedChain := newBitcoinContainmentChain(t, db, testnet, node.URL, map[string]string{"BITCOIN_OUTBOUND_ENABLED": "true"})
				if err := composedChain.Provision(context.Background()); err != nil {
					t.Fatalf("provision composed Bitcoin: %v", err)
				}
				depositOnlyChain := newBitcoinContainmentChain(t, db, testnet, node.URL, nil)
				if err := depositOnlyChain.Provision(context.Background()); err != nil {
					t.Fatalf("provision deposit-only Bitcoin: %v", err)
				}
				bareChain := newBitcoinContainmentChain(t, db, testnet, node.URL, map[string]string{"BITCOIN_CANONICAL_ENABLED": "false"})
				requireCanonicalDisabledRefusal(t, bareChain.Provision(context.Background()), "BITCOIN_CANONICAL_ENABLED")
				return composedChain, depositOnlyChain, bareChain
			},
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)
				chain := newBitcoinContainmentChain(t, db, config.ModeMainnet, node.URL, nil)
				seedBitcoinSignerBinding(t, db, chain)
				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("provision mainnet deposit-only Bitcoin: %v", err)
				}
				return chain
			},
		},
		{
			// EVM publishes the largest cell count of any family — two standards
			// (native and ERC-20) per runtime network — and until this row existed
			// it had no store-level admission proof at all: its only store test
			// listed assets and never issued a money command.
			name: "evm", chainCode: "ethereum",
			network:   models.BlockchainNetwork(models.EthereumTestnetSepolia),
			networkID: constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
			decimals:  18, addressType: "evm_hex",
			destination:        "0x742d35Cc6634C0532925a3b844Bc454e4438f44e",
			mainnetDestination: "0x742d35Cc6634C0532925a3b844Bc454e4438f44e",
			mainnetNetworkID:   constants.GetEthereumBlockchainID(models.EthereumMainnet),
			// This row read "no mainnet arm ... an audited operator step this
			// package has no fixture for". That was never the blocker, and the
			// correction matters because the stated reason made a bug look like a
			// policy.
			//
			// The operator step is real — mainnet Provision deliberately does not
			// seed the canonical configuration ("those rows are the money-safety
			// contract and must not be created implicitly at startup", evm.go) — but
			// it is two calls, and loadEVMChain already takes the mode explicitly
			// for exactly this seam. Both are performed below.
			//
			// What actually kept this arm from existing is that NO mainnet EVM
			// composition could reach Provision at all. selectCanonicalTerminalVerifier
			// returns an UNPROVABLE verifier on mainnet by design, and the
			// provisioning preflight failed on its verdict — so Provision, Ready,
			// and the activation hook all went down with the history lane, and
			// app.New aborted. The runtime now provisions deposit-only and the
			// history refusal stays durable, which is what the code always said it
			// did (evmruntime.preflightHistoryCoverage).
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				networkID := constants.GetEthereumBlockchainID(models.EthereumMainnet)
				// Init admits the custody binding and mainnet never invents one, so
				// the row has to exist before the chain is loaded, not after.
				address, path := deriveBuiltinBindingIdentity(t, networkID, "")
				seedBuiltinEVMSignerBinding(t, db, networkID, address, path)
				if err := evmprovisioning.SeedEVMCanonical(
					context.Background(), db, []evmprovisioning.Network{{
						BlockchainID: networkID, ChainID: evmEthereumMainnetChainID,
						NativeDecimals: 18, RequiredConfirmations: 12,
					}}, "mainnet-admission-matrix",
				); err != nil {
					t.Fatalf("perform the audited mainnet canonical EVM provisioning step: %v", err)
				}
				chain := loadEVMChain(t, db,
					evmCompositionNodeFor(t, evmEthereumMainnetChainID), nil, config.ModeMainnet)
				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("provision mainnet deposit-only EVM: %v", err)
				}
				return chain
			},
			provision: func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain) {
				t.Helper()
				node := evmCompositionNode(t)
				composedChain, err := provisionEVMChain(t, db, node, map[string]string{
					"EVM_OUTBOUND_ENABLED":       "true",
					"EVM_OUTBOUND_POLICIES_JSON": "[" + validEVMOutboundPolicyJSON(evmSepoliaChainID) + "]",
				})
				if err != nil {
					t.Fatalf("provision composed EVM: %v", err)
				}
				depositOnlyChain, err := provisionEVMChain(t, db, node, nil)
				if err != nil {
					t.Fatalf("provision deposit-only EVM: %v", err)
				}
				// No bare arm: EVM's canonical refusal fires in Init
				// (requireCanonicalEVM), one step EARLIER than the other four
				// families, which refuse in Provision. A chain that never
				// initialized is never appended to app.App.Chains, so unlike the
				// other four there is no bare chain object a composition root could
				// hand the store even by mistake. That is a stronger guarantee, not
				// a missing case, and evm_canonical tests cover the Init refusal.
				return composedChain, depositOnlyChain, nil
			},
		},
	}
}

// requireCanonicalDisabledRefusal insists Provision refused for the specific
// setting the bare arm turned off, not merely that some wiring failure
// happened — the same "which one, not merely that one fired" discipline
// requireRuntimeRefusal applies on the store side of the same arm.
func requireCanonicalDisabledRefusal(t *testing.T, err error, setting string) {
	t.Helper()
	if err == nil {
		t.Fatalf("provisioned successfully with %s=false", setting)
	}
	if !strings.Contains(err.Error(), setting) {
		t.Fatalf("refused with %q, which does not name %s", err, setting)
	}
}

// admissionRuntimes holds the three chain objects one family's real Provision
// produced, so the matrix can build one store per STATE across every family
// rather than one store per family — which is what the router does.
type admissionRuntimes struct {
	composed, depositOnly, bare Chain
}

// TestTheAdversarialAdmissionMatrixAdmitsEveryPublishedCapability is the
// composition-level proof that the public API can serve all five families.
//
// Four of them could serve none of it: only evmChain implemented
// PublicAssetCapabilityProvider, CollectPublicAssetCapabilities silently skips a
// chain that does not, and the admission helpers then read the zero
// RuntimeAssetCapability — so every deposit-wallet and withdrawal request for
// Tron, Solana, XRPL and Bitcoin was refused as "runtime". On mainnet the legacy
// per-chain routes are not mounted at all, leaving no other way in: a stablecoin
// gateway that could not take a deposit.
//
// Every family is provisioned onto ONE database and the stores are built over
// the WHOLE enabled slice, one per state, exactly as App.PublicAPIStore does.
// Collecting a family at a time exercises every ownership, duplicate and
// enabled-network check at length one, where a first-element bug and a
// whole-set bug are the same program.
func TestTheAdversarialAdmissionMatrixAdmitsEveryPublishedCapability(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	matrix := adversarialAdmissionMatrix()
	runtimes := make(map[string]admissionRuntimes, len(matrix))
	var composed, depositOnly, bare []Chain
	for _, chain := range matrix {
		composedChain, depositOnlyChain, bareChain := chain.provision(t, db)
		runtimes[chain.name] = admissionRuntimes{composedChain, depositOnlyChain, bareChain}
		composed = append(composed, composedChain)
		depositOnly = append(depositOnly, depositOnlyChain)
		if bareChain != nil {
			bare = append(bare, bareChain)
		}
	}

	composedStore := publicAPIStore(t, db, true, composed)
	depositOnlyStore := publicAPIStore(t, db, true, depositOnly)
	bareStore := publicAPIStore(t, db, true, bare)
	// The same composed runtimes on a replica that does not run the deposit-wallet
	// worker. This is the one input the store cannot derive from the chains — in
	// production it is App.DepositWalletAllocationTask != nil — and it is a real
	// deployment shape (an API host beside a worker host), so both of its values
	// belong in the matrix.
	apiOnlyStore := publicAPIStore(t, db, false, composed)

	for _, chain := range matrix {
		t.Run(chain.name, func(t *testing.T) {
			state := runtimes[chain.name]
			assetID := nativeAssetID(chain.networkID)

			// Fully composed: both money paths open.
			if err := admitDepositWallet(t, composedStore, chain, chain.networkID, assetID, "composed"); err != nil {
				t.Fatalf("a composed %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			if err := admitWithdrawal(t, composedStore, chain, assetID, chain.destination, "composed"); err != nil {
				t.Fatalf("a composed %s withdrawal lane refused a withdrawal: %v", chain.name, err)
			}

			// Provisioned without a withdrawal lane — the shape the mainnet A0
			// containment refusals leave behind. Deposits must still work, and
			// the capability must report the absent lane rather than restate
			// the operator's switch.
			if err := admitDepositWallet(t, depositOnlyStore, chain, chain.networkID, assetID, "deposit-only"); err != nil {
				t.Fatalf("a deposit-only %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t, admitWithdrawal(t, depositOnlyStore, chain, assetID, chain.destination, "deposit-only"),
				chain.name+" withdrawal without a composed lane")

			// An API-only replica advertises no deposit at all, however composed
			// the runtime is: nothing here would ever derive the address.
			requireRuntimeRefusal(t,
				admitDepositWallet(t, apiOnlyStore, chain, chain.networkID, assetID, "api-only"),
				chain.name+" deposit wallet on a replica with no allocation worker")
			// And the withdrawal lane is untouched by that switch, which is what
			// makes the refusal above about the deposit worker rather than about
			// the store having failed closed on everything.
			if err := admitWithdrawal(t, apiOnlyStore, chain, assetID, chain.destination, "api-only"); err != nil {
				t.Fatalf("the deposit-worker switch also closed the %s withdrawal lane: %v", chain.name, err)
			}

			// Canonical disabled: Provision refused before composing anything, so
			// this replica can neither observe a deposit nor pay one out, and it
			// advertises neither — even though the native asset composed's real
			// Provision, moments earlier on this same database, already activated.
			if state.bare != nil {
				requireRuntimeRefusal(t, admitDepositWallet(t, bareStore, chain, chain.networkID, assetID, "bare"),
					chain.name+" deposit wallet without a canonical runtime")
				requireRuntimeRefusal(t, admitWithdrawal(t, bareStore, chain, assetID, chain.destination, "bare"),
					chain.name+" withdrawal without a canonical runtime")
			}

			// The sweep capability has no public command to drive — the store
			// exposes exactly two, CreateQueuedDepositWallet and
			// CreateQueuedWithdrawal — so what the API can get wrong about it is
			// what it PUBLISHES. Assert that against the composed module's own
			// policy, through the same store, so a module that advertises
			// consolidation its policy cannot select is caught here.
			requirePublishedSweepMatchesPolicy(t, composedStore, state.composed, chain.networkID)
		})
	}
}

// TestTheAdversarialAdmissionMatrixOnMainnet is the same matrix for the mode
// that holds customer money.
//
// Mainnet publishes a DIFFERENT, smaller capability set: the A0 containment
// refusals leave every family deposit-only. That set had one real-composition
// proof (Bitcoin's) and four struct literals calling buildWithdrawalWorker
// directly — which never run envconfig -> Init -> Provision and never touch a
// store, so nothing showed that the smaller set is actually the one a mainnet
// replica publishes, or that its deposits are admissible.
//
// Each arm here runs the audited operator step mainnet genuinely requires (the
// custody binding row, which mainnet never invents) and then the same Provision
// a deployment runs.
func TestTheAdversarialAdmissionMatrixOnMainnet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	matrix := adversarialAdmissionMatrix()
	var modules []Chain
	var families []admissionChain
	for _, chain := range matrix {
		if chain.mainnet == nil {
			continue
		}
		modules = append(modules, chain.mainnet(t, db))
		families = append(families, chain)
	}
	if len(families) == 0 {
		t.Fatal("no family has a mainnet arm, so this test asserts nothing")
	}

	store := publicAPIStore(t, db, true, modules)
	for index, chain := range families {
		t.Run(chain.name, func(t *testing.T) {
			assetID := nativeAssetID(chain.mainnetNetworkID)
			// The ADMITTED direction first: containment must not have broken
			// mainnet deposit ingestion, which is the whole point of containing
			// the spend lanes rather than the chain.
			if err := admitDepositWallet(t, store, chain, chain.mainnetNetworkID, assetID, "mainnet"); err != nil {
				t.Fatalf("mainnet %s refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t,
				admitWithdrawal(t, store, chain, assetID, chain.mainnetDestination, "mainnet"),
				"mainnet "+chain.name+" withdrawal under the A0 containment")

			// And the published set really is smaller than the testnet one: no
			// mainnet capability advertises a withdrawal or a sweep. Read from
			// the module rather than from the store so a family that published
			// nothing at all fails here rather than passing by absence.
			provider, ok := modules[index].(PublicAssetCapabilityProvider)
			if !ok {
				t.Fatalf("mainnet %s publishes no capabilities at all", chain.name)
			}
			capabilities := provider.PublicAssetCapabilities()
			if len(capabilities) == 0 {
				t.Fatalf("mainnet %s published an empty capability set, so the deposit "+
					"admission above cannot have come from a capability", chain.name)
			}
			var nativeDeposits bool
			for _, capability := range capabilities {
				if capability.Standard == models.AssetStandardNative {
					nativeDeposits = capability.DepositEnabled
				}
				if capability.WithdrawalEnabled || capability.SweepEnabled {
					t.Fatalf("mainnet %s advertised a money lane the A0 containment "+
						"refuses to compose: %#v", chain.name, capability)
				}
			}
			// Only the NATIVE deposit is required. A family's token standards
			// answer for themselves and some correctly say no on every mode —
			// Solana's SPL has no associated-token-account activation path and
			// XRPL's issued currencies need a trust line — so requiring every
			// standard here would demand a deposit address that rejects payments.
			if !nativeDeposits {
				t.Fatalf("mainnet %s stopped admitting native deposits, so the "+
					"admission above cannot have come from its capability", chain.name)
			}
		})
	}
}

// TestBitcoinCapabilitiesFollowTheUTXOIngester.
//
// Tasks() schedules neither money lane without the ingester, and neither could
// do anything if it did: both spend a coin set only the ingester fills, so every
// request would report insufficient funds — a report identical to an empty
// wallet. Advertising a lane in that state promises work this replica performs
// nowhere.
func TestBitcoinCapabilitiesFollowTheUTXOIngester(t *testing.T) {
	chain := &bitcoinChain{
		cfg: bitcoinConfig{Mode: config.ModeTestnet}, bundle: &bitcoinruntime.Bundle{},
		withdrawalWorker: &bitcoinoutbound.Worker{}, sweepWorker: &bitcoinoutbound.Worker{},
		assetRevision: admissionRevision,
	}
	capabilities := chain.PublicAssetCapabilities()
	if len(capabilities) != 1 {
		t.Fatalf("Bitcoin capabilities = %#v, want exactly the native asset", capabilities)
	}
	if !capabilities[0].DepositEnabled {
		t.Fatal("a provisioned Bitcoin runtime must still take deposits without the ingester")
	}
	if capabilities[0].WithdrawalEnabled || capabilities[0].SweepEnabled {
		t.Fatalf("Bitcoin advertised a spending lane with no UTXO ingester: %#v", capabilities[0])
	}

	chain.ingester = &bitcoinutxo.Ingester{}
	capabilities = chain.PublicAssetCapabilities()
	if !capabilities[0].WithdrawalEnabled || !capabilities[0].SweepEnabled {
		t.Fatalf("Bitcoin refused its own composed lanes: %#v", capabilities[0])
	}
}

// TestSolanaAdvertisesSPLExactlyAsFarAsTheLaneReaches.
//
// SPL sits on both sides of the line, and the two halves are decided by
// different facts.
//
// WITHDRAWAL is advertised: solanaoutbound's claim query reads
// `standard IN ('native','solana_spl')` and the signer builds TransferChecked,
// so a composed worker pays an SPL token out exactly as it pays SOL. Leaving it
// off would make the whole path unreachable — admission ANDs this capability
// with the database flag, and CreateQueuedWithdrawal is the only writer of
// withdrawals rows.
//
// DEPOSIT is not. An SPL balance lives in an associated token account that must
// exist and be rent-funded before a transfer can land, and nothing in this
// process creates one for a deposit wallet: allocation derives the owner address
// and stops. Advertising the deposit hands the merchant an address the cluster
// will reject every payment to. R6 builds that activation path; until it exists,
// this is the honest answer, and Token-2022 stays unadvertised entirely.
//
// SCOPE: this injects a bundle and a worker, so it checks the MAPPING from
// composed state to published capability — independent of and narrower than
// the admission matrix above, which drives this same mapping through real
// composition.
func TestSolanaAdvertisesSPLExactlyAsFarAsTheLaneReaches(t *testing.T) {
	chain := &solanaChain{
		cfg: solanaConfig{Mode: config.ModeTestnet}, bundle: &solanaruntime.Bundle{},
		withdrawalWorker: &solanaoutbound.Worker{}, assetRevision: admissionRevision,
	}
	found := false
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard == models.AssetStandardSolanaToken2022 {
			t.Fatal("Solana advertised Token-2022 before R6 completed its profile")
		}
		if capability.Standard != models.AssetStandardSolanaSPL {
			continue
		}
		found = true
		if capability.DepositEnabled {
			t.Fatal("Solana advertised an SPL deposit with no associated-token-account " +
				"activation path; every payment to that address would be rejected")
		}
		if !capability.WithdrawalEnabled {
			t.Fatalf("SPL capability = %#v, want withdrawal with a composed worker", capability)
		}
	}
	if !found {
		t.Fatal("Solana advertised no SPL capability; every SPL withdrawal would be refused")
	}
}

// seedAdmissionNetwork writes the durable half of the intersection: an active
// chain, this network under its canonical ID, and one active native asset with
// every persisted flag set. Everything the assertions then observe comes from
// the runtime side.
func seedAdmissionNetwork(t *testing.T, db *gorm.DB, chain admissionChain) uuid.UUID {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: chain.chainCode + "-native", Name: chain.chainCode,
		Symbol: strings.ToUpper(chain.chainCode[:3]), IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s coin: %v", chain.name, err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: chain.chainCode, Name: chain.chainCode,
		Symbol: strings.ToUpper(chain.chainCode[:3]), NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed %s chain: %v", chain.name, err)
	}
	// The blockchain row carries the module's own constant ID: the capability
	// names that network, and a fixture-invented UUID would make the whole
	// intersection miss for a reason that has nothing to do with capabilities.
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: chain.networkID, ChainID: chainID, Name: chain.name,
		Symbol: strings.ToUpper(chain.chainCode[:3]), Network: chain.network,
	}).Error; err != nil {
		t.Fatalf("seed %s network: %v", chain.name, err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: chain.networkID, Revision: 1,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: "sha256:admission-" + chain.networkID.String(),
		CreatedBy:   "public-asset-admission-test", ActivatedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed %s allowlist: %v", chain.name, err)
	}
	assetID := uuid.New()
	decimals := chain.decimals
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: chain.networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed %s native asset: %v", chain.name, err)
	}
	verifiedPosition := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: chain.networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed %s asset state: %v", chain.name, err)
	}
	return assetID
}

// publicAPIStore builds the public API store from the same inputs
// App.PublicAPIStore reads, through the same two production constructors:
//
//   - the capability set from CollectPublicAssetCapabilities over the WHOLE
//     enabled chain slice, not one chain at a time;
//   - the deposit-wallet address types from DepositWalletAllocatorRegistry, the
//     one function that also produces App.DepositWalletAddressTypes — so a
//     module whose allocator derives a different address type than the API
//     admits fails here, which a restated fixture string cannot detect;
//   - the store itself from repositories.NewExternalAPIStore over the
//     repositories aggregate, not the SQL constructor beneath it.
//
// It differs from App.PublicAPIStore in exactly one respect: depositWorkerReady
// is a parameter rather than App.DepositWalletAllocationTask != nil, because
// this package cannot import internal/app (internal/app imports it). Both of its
// values are exercised below, and internal/app's own
// TestComposedApplicationServesItsOwnPublicAPIStore drives the live expression.
func publicAPIStore(
	t *testing.T, db *gorm.DB, depositWorkerReady bool, modules []Chain,
) *repositories.SQLExternalAPIStore {
	t.Helper()
	capabilities, err := CollectPublicAssetCapabilities(modules, depositWorkerReady)
	if err != nil {
		t.Fatalf("collect public asset capabilities: %v", err)
	}
	registry, err := DepositWalletAllocatorRegistry(modules)
	if err != nil {
		t.Fatalf("build the deposit wallet allocator registry: %v", err)
	}
	store, err := repositories.NewExternalAPIStore(
		repositories.NewRepositories(db).Blockchain,
		EnabledBlockchainIDs(modules),
		registry.AddressTypes(),
		capabilities,
	)
	if err != nil {
		t.Fatalf("construct the external API store: %v", err)
	}
	return store
}

// literalAPIStore is publicAPIStore for a chain module that is a STRUCT LITERAL
// rather than a composed runtime. Such a module has no wallet manager, so
// DepositWalletAllocatorRegistry cannot derive an address type from it and the
// caller has to name one — which is the divergence from production this helper
// exists to keep visible and confined to its one caller,
// published_asset_listing_test.go's Solana listing fixture.
func literalAPIStore(
	t *testing.T, db *gorm.DB, addressType string, module Chain,
) *repositories.SQLExternalAPIStore {
	t.Helper()
	capabilities, err := CollectPublicAssetCapabilities([]Chain{module}, true)
	if err != nil {
		t.Fatalf("collect public asset capabilities: %v", err)
	}
	networkIDs := EnabledBlockchainIDs([]Chain{module})
	addressTypes := make(map[uuid.UUID]string, len(networkIDs))
	for _, networkID := range networkIDs {
		addressTypes[networkID] = addressType
	}
	store, err := repositories.NewExternalAPIStore(
		repositories.NewRepositories(db).Blockchain, networkIDs, addressTypes, capabilities)
	if err != nil {
		t.Fatalf("construct the external API store: %v", err)
	}
	return store
}

// requirePublishedSweepMatchesPolicy checks the one thing the public API can get
// wrong about consolidation. There is no sweep COMMAND to drive — the store
// exposes CreateQueuedDepositWallet and CreateQueuedWithdrawal and nothing else,
// and the executable side lives in each family's sweep lane — so the API's whole
// contribution is the flag it publishes, which must equal the composed module's
// own asset-exact policy.
//
// Publishing it for an asset the policy does not name is silent and permanent:
// the planner resolves work by {namespace, reference, asset_key} and skips the
// asset forever, so deposits accumulate in per-wallet addresses while the
// merchant is told they consolidate.
func requirePublishedSweepMatchesPolicy(
	t *testing.T, store *repositories.SQLExternalAPIStore, module Chain, networkID uuid.UUID,
) {
	t.Helper()
	provider, ok := module.(PublicAssetCapabilityProvider)
	if !ok {
		t.Fatal("the composed module publishes no capabilities at all")
	}
	var expected bool
	var found bool
	for _, capability := range provider.PublicAssetCapabilities() {
		if capability.NetworkID != networkID || capability.Standard != models.AssetStandardNative {
			continue
		}
		found = true
		expected = capability.SweepEnabled && slices.Contains(capability.SweepAssetKeys, "native")
	}
	if !found {
		t.Fatalf("the composed module publishes no native capability for %s", networkID)
	}
	records, err := store.ListAssets(
		context.Background(), admissionProjectID, repositories.AssetListQuery{Limit: 200})
	if err != nil {
		t.Fatalf("list the published assets: %v", err)
	}
	for _, record := range records {
		if record.NetworkID != networkID || record.Standard != models.AssetStandardNative {
			continue
		}
		if record.SweepEnabled != expected {
			t.Fatalf("the API publishes sweep=%t for the native asset on %s, but the "+
				"composed runtime's policy says %t", record.SweepEnabled, networkID, expected)
		}
		return
	}
	t.Fatalf("the native asset on %s is missing from the public listing entirely", networkID)
}

// seedSignerBinding performs the audited operator step a MAINNET network
// requires before it can be provisioned. chain_signer_bindings is immutable and
// records where funds actually are, so mainnet never invents one
// (provisioning.ErrSignerBindingRequired) — a mainnet fixture that skipped this
// would fail for a reason that has nothing to do with the capability under test.
func seedSignerBinding(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, chain signerBindingProvider,
) {
	t.Helper()
	binding, err := chain.signerBinding()
	if err != nil {
		t.Fatalf("derive the signer binding for %s: %v", networkID, err)
	}
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by,
			change_reason, created_at
		) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, 'test', ?, CURRENT_TIMESTAMP)
	`, networkID, binding.Profile, binding.DerivationScheme, int64(binding.CoinType),
		binding.MainAddress, binding.MainDerivationPath, binding.ChangeReason).Error; err != nil {
		t.Fatalf("seed the signer binding for %s: %v", networkID, err)
	}
}

// signerBindingProvider is what every chain module already is: each derives its
// custody identity from the wallet manager Init built. Naming the shape here
// keeps one seeder for all five families instead of one per family.
type signerBindingProvider interface {
	signerBinding() (*provisioning.SignerBinding, error)
}

// evmEthereumMainnetChainID is the eip155 reference the mainnet arm's node must
// claim. Admission refuses a node whose eth_chainId names a different network.
const evmEthereumMainnetChainID = 1

// seedBuiltinEVMSignerBinding is seedSignerBinding for the one family that
// admits its custody row during Init rather than Provision. The other four are
// constructed first and asked for their derived identity; EVM has to be handed
// one before it exists, so the identity is derived straight from the same
// mnemonic and coin type addEthereum will use. The literal column values are the
// ones admitDynamicSignerBindings compares against — a drift in any of them is
// refused, which is what makes this a fixture for the operator step rather than
// a way around it.
func seedBuiltinEVMSignerBinding(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, mainAddress, mainPath string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by,
			change_reason, created_at
		) VALUES (?, ?, 'bip44', ?, ?, ?, CURRENT_TIMESTAMP, 'test',
			'mainnet EVM custody binding fixture', CURRENT_TIMESTAMP)
	`, networkID, ethereumEnvSignerProfile, int64(utils.EthereumCoinType),
		mainAddress, mainPath).Error; err != nil {
		t.Fatalf("seed the built-in EVM signer binding for %s: %v", networkID, err)
	}
}

// solanaMainnetCompositionNode is solanaCompositionNode serving mainnet-beta's
// real genesis hash. Provision refuses a node whose genesis does not start with
// the reference this runtime serves, so a mainnet-configured composition needs a
// node that actually claims mainnet.
func solanaMainnetCompositionNode(t *testing.T) string {
	t.Helper()
	return solanaCompositionNodeServing(t, solanaMainnetGenesis)
}

// xrplMainnetCompositionNode is xrplSweepTestNode reporting mainnet's network
// id. network_id is the only signal that names the network on XRPL, and it is
// derived from the CAIP-2 reference the runtime serves because on this chain
// they are the same number.
func xrplMainnetCompositionNode(t *testing.T) string {
	t.Helper()
	id, err := strconv.ParseUint(xrplruntime.MainnetReference, 10, 32)
	if err != nil {
		t.Fatalf("parse the XRPL mainnet reference: %v", err)
	}
	return xrplTestNodeReporting(t, map[string]any{
		"build_version": "2.2.0", "network_id": id,
	})
}

func admitDepositWallet(
	t *testing.T, store *repositories.SQLExternalAPIStore, chain admissionChain,
	networkID, assetID uuid.UUID, state string,
) error {
	t.Helper()
	label := chain.name + "-deposit-" + state
	_, err := store.CreateQueuedDepositWallet(
		context.Background(), admissionProjectID, admissionClaim(label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: label,
			AssetIDs: []uuid.UUID{assetID}, RequestedBy: "public-asset-admission-test",
		})
	return err
}

func admitWithdrawal(
	t *testing.T, store *repositories.SQLExternalAPIStore, chain admissionChain,
	assetID uuid.UUID, destination, state string,
) error {
	t.Helper()
	label := chain.name + "-withdrawal-" + state
	_, err := store.CreateQueuedWithdrawal(
		context.Background(), admissionProjectID, admissionClaim(label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: destination,
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "public-asset-admission-test",
		})
	return err
}

// requireRuntimeRefusal insists on the refusal the capability produces, not
// merely on failure. Every persisted flag in the fixture is set, so a refusal
// for any other reason — a mistyped asset id, an inactive chain — would pass a
// bare "err != nil" check while proving nothing about the runtime gate.
func requireRuntimeRefusal(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s was admitted; nothing on this replica can perform it", what)
	}
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("%s failed with %v, want an asset-capability refusal", what, err)
	}
	if !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("%s was refused by the database rather than by the runtime capability: %v", what, err)
	}
}

func admissionClaim(label string) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key: label, Operation: "POST /api/v1/test",
		RequestHash: sha256.Sum256([]byte(label)),
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
}
