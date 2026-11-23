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

const admissionRevision = int64(1)

// All arms come from real Provision; bare (canonical off) is a state no live replica presents: defence in depth.
type admissionChain struct {
	name        string
	chainCode   string
	network     models.BlockchainNetwork
	networkID   uuid.UUID
	decimals    int
	addressType string
	// Must be valid addresses, or a refusal would be about the address rather than the capability.
	destination        string
	mainnetDestination string

	mainnetNetworkID uuid.UUID

	// Read only by published_asset_listing_test.go's Solana fixture; the matrix uses provision.
	composed Chain

	// Returns composed, depositOnly and bare in that order; a nil bare means the family cannot present one.
	provision func(t *testing.T, db *gorm.DB) (composed, depositOnly, bare Chain)

	// Runs the audited mainnet operator step, then Provision; nil means no mainnet arm.
	mainnet func(t *testing.T, db *gorm.DB) Chain
}

// Every cell is asserted in both directions, the admitted one first.
func adversarialAdmissionMatrix() []admissionChain {
	testnet := config.ModeTestnet
	return []admissionChain{
		{
			name: "tron", chainCode: "tron",
			network:   models.BlockchainNetwork(models.TronTestnetNile),
			networkID: constants.GetTronBlockchainID(models.TronTestnetNile),
			decimals:  6, addressType: "tron_base58check",
			// Tron addresses are network-independent, so one serves both networks.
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
				// Mainnet requires the operator's restated confirmation depth, part of the audited step.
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
				// loadXRPLChain enables outbound by default, so only depositOnly needs an override.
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
			// Bech32 carries a network prefix, so Bitcoin's two destinations differ.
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
			name: "evm", chainCode: "ethereum",
			network:   models.BlockchainNetwork(models.EthereumTestnetSepolia),
			networkID: constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
			decimals:  18, addressType: "evm_hex",
			destination:        "0x742d35Cc6634C0532925a3b844Bc454e4438f44e",
			mainnetDestination: "0x742d35Cc6634C0532925a3b844Bc454e4438f44e",
			mainnetNetworkID:   constants.GetEthereumBlockchainID(models.EthereumMainnet),
			mainnet: func(t *testing.T, db *gorm.DB) Chain {
				t.Helper()
				networkID := constants.GetEthereumBlockchainID(models.EthereumMainnet)
				// EVM admits its binding in Init and mainnet never invents one, so seed it before loading.
				address, path := deriveBuiltinBindingIdentity(t, networkID, "")
				seedBuiltinEVMSignerBinding(t, db, networkID, ethereumEnvSignerProfile, address, path)
				if err := evmprovisioning.SeedEVMCanonical(
					context.Background(), db, []evmprovisioning.Network{{
						BlockchainID: networkID, ChainID: evmEthereumMainnetChainID,
						NativeDecimals: 18, RequiredConfirmations: 12,
					}}, "mainnet-admission-matrix",
				); err != nil {
					t.Fatalf("perform the audited mainnet canonical EVM provisioning step: %v", err)
				}
				// Mainnet sends ETHERSCAN_API_KEY over https alone; composing asks it nothing.
				chain := loadEVMChain(t, db, evmCompositionNodeFor(t, evmEthereumMainnetChainID),
					map[string]string{"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": "64",
						"ETHERSCAN_BASE_URL": "https://etherscan.invalid/v2/api"}, config.ModeMainnet)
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
				// No bare arm: EVM refuses in Init, so no bare chain object can ever reach the store.
				return composedChain, depositOnlyChain, nil
			},
		},
	}
}

func requireCanonicalDisabledRefusal(t *testing.T, err error, setting string) {
	t.Helper()
	if err == nil {
		t.Fatalf("provisioned successfully with %s=false", setting)
	}
	if !strings.Contains(err.Error(), setting) {
		t.Fatalf("refused with %q, which does not name %s", err, setting)
	}
}

type admissionRuntimes struct {
	composed, depositOnly, bare Chain
}

// One database, stores built over the whole enabled slice: per-family collection hides whole-set bugs.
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
	// An API host beside a worker host: the one input the store cannot derive from the chains.
	apiOnlyStore := publicAPIStore(t, db, false, composed)

	for _, chain := range matrix {
		t.Run(chain.name, func(t *testing.T) {
			state := runtimes[chain.name]
			assetID := nativeAssetID(chain.networkID)

			if err := admitDepositWallet(t, composedStore, chain, chain.networkID, assetID, "composed"); err != nil {
				t.Fatalf("a composed %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			if err := admitWithdrawal(t, composedStore, chain, assetID, chain.destination, "composed"); err != nil {
				t.Fatalf("a composed %s withdrawal lane refused a withdrawal: %v", chain.name, err)
			}

			if err := admitDepositWallet(t, depositOnlyStore, chain, chain.networkID, assetID, "deposit-only"); err != nil {
				t.Fatalf("a deposit-only %s runtime refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t, admitWithdrawal(t, depositOnlyStore, chain, assetID, chain.destination, "deposit-only"),
				chain.name+" withdrawal without a composed lane")

			requireRuntimeRefusal(t,
				admitDepositWallet(t, apiOnlyStore, chain, chain.networkID, assetID, "api-only"),
				chain.name+" deposit wallet on a replica with no allocation worker")
			if err := admitWithdrawal(t, apiOnlyStore, chain, assetID, chain.destination, "api-only"); err != nil {
				t.Fatalf("the deposit-worker switch also closed the %s withdrawal lane: %v", chain.name, err)
			}

			if state.bare != nil {
				requireRuntimeRefusal(t, admitDepositWallet(t, bareStore, chain, chain.networkID, assetID, "bare"),
					chain.name+" deposit wallet without a canonical runtime")
				requireRuntimeRefusal(t, admitWithdrawal(t, bareStore, chain, assetID, chain.destination, "bare"),
					chain.name+" withdrawal without a canonical runtime")
			}

			requirePublishedSweepMatchesPolicy(t, composedStore, state.composed, chain.networkID)
		})
	}
}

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
			if err := admitDepositWallet(t, store, chain, chain.mainnetNetworkID, assetID, "mainnet"); err != nil {
				t.Fatalf("mainnet %s refused a deposit wallet: %v", chain.name, err)
			}
			requireRuntimeRefusal(t,
				admitWithdrawal(t, store, chain, assetID, chain.mainnetDestination, "mainnet"),
				"mainnet "+chain.name+" withdrawal with no payout lane composed")

			// Read from the module, so a family that published nothing fails instead of passing by absence.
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
					t.Fatalf("mainnet %s advertised a money lane its deposit-only "+
						"configuration did not compose: %#v", chain.name, capability)
				}
			}
			// Native only: SPL and XRPL issued deposits correctly say no on every mode.
			if !nativeDeposits {
				t.Fatalf("mainnet %s stopped admitting native deposits, so the "+
					"admission above cannot have come from its capability", chain.name)
			}
		})
	}
}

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

// Scope: injected bundle and worker, so this checks only the mapping; the matrix covers real composition.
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
	// The module's own constant ID: an invented one would miss the intersection for an unrelated reason.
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

// Mirrors App.PublicAPIStore, except depositWorkerReady is a parameter: this package cannot import internal/app.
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

// For a struct-literal module with no wallet manager, so the caller names the address type.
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
		expected = capability.SweepEnabled && slices.Contains(capability.SweepAssetKeys(), "native")
	}
	if !found {
		t.Fatalf("the composed module publishes no native capability for %s", networkID)
	}
	records, err := store.ListAssets(
		context.Background(), repositories.AssetListQuery{Limit: 200})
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

// Mainnet never invents a binding, so a mainnet fixture must seed one or fail for an unrelated reason.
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

type signerBindingProvider interface {
	signerBinding() (*provisioning.SignerBinding, error)
}

const evmEthereumMainnetChainID = 1

// EVM admits its binding in Init, so the identity is derived from the mnemonic addEthereum will use.
func seedBuiltinEVMSignerBinding(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, profile, mainAddress, mainPath string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by,
			change_reason, created_at
		) VALUES (?, ?, 'bip44', ?, ?, ?, CURRENT_TIMESTAMP, 'test',
			'mainnet EVM custody binding fixture', CURRENT_TIMESTAMP)
	`, networkID, profile, int64(utils.EthereumCoinType),
		mainAddress, mainPath).Error; err != nil {
		t.Fatalf("seed the built-in EVM signer binding for %s: %v", networkID, err)
	}
}

func solanaMainnetCompositionNode(t *testing.T) string {
	t.Helper()
	return solanaCompositionNodeServing(t, solanaMainnetGenesis)
}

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
		context.Background(), admissionClaim(label),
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
		context.Background(), admissionClaim(label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: destination,
			DestinationType:    string(models.WithdrawalDestinationAddress),
			FeePolicy:          string(models.WithdrawalFeePolicyNormal),
			RequestedBy:        "public-asset-admission-test",
		})
	return err
}

// Insists on the capability refusal: a bare err != nil also passes on a mistyped asset id.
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
