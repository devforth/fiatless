package chains

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestBuiltinNodeIdentityPreflightRedactsEndpointErrors(t *testing.T) {
	server := httptest.NewServer(nil)
	endpoint := server.URL + "/rpc-path-secret?token=query-secret"
	server.Close()

	tests := []struct {
		name      string
		configure func(*evmChain)
		add       func(*evmChain, Deps) error
	}{
		{
			name: "ethereum",
			configure: func(chain *evmChain) {
				chain.cfg.EthereumMnemonic = dynamicTestMnemonic
				chain.cfg.EthereumNodeUrl = endpoint
				chain.cfg.EthereumRPS = 1
			},
			add: (*evmChain).addEthereum,
		},
		{
			name: "bsc",
			configure: func(chain *evmChain) {
				chain.cfg.BSCMnemonic = dynamicTestMnemonic
				chain.cfg.BSCNodeUrl = endpoint
				chain.cfg.BSCRPS = 1
			},
			add: (*evmChain).addBSC,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := &evmChain{cfg: evmConfig{Mode: config.ModeTestnet}}
			test.configure(chain)
			err := test.add(chain, Deps{Context: context.Background()})
			if err == nil {
				t.Fatal("unavailable built-in node passed identity preflight")
			}
			for _, secret := range []string{server.URL, "rpc-path-secret", "query-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("built-in node admission error leaked %q: %v", secret, err)
				}
			}
		})
	}
}

// Tron's rule: plaintext only to a literal loopback or private address; a name never decides.
func TestEVMNodeTransportGateRequiresTLSForPublicMainnetNodes(t *testing.T) {
	for _, public := range []string{
		"http://cloudflare-eth.com", "http://203.0.113.7:8545", "HTTP://eth-node.internal:8545",
		"http://node.example.com/v3/path-secret?key=query-secret",
	} {
		err := nodeTransportGate(config.ModeMainnet, "ETHEREUM_NODE_URL", public, false)
		if err == nil || !strings.Contains(err.Error(), "ETHEREUM_NODE_URL") ||
			!strings.Contains(err.Error(), "https://") || strings.Contains(err.Error(), "-secret") {
			t.Fatalf("mainnet plaintext to %s: %v, want a refusal naming the setting and https, not the URL",
				public, err)
		}
	}
	for _, admitted := range []string{
		"https://eth.example.com/v3/key", "http://127.0.0.1:8545", "http://localhost:8545",
		"http://10.0.3.9:8545", "http://192.168.1.20", "http://172.16.0.4:8545", "http://[::1]:8545",
	} {
		if err := nodeTransportGate(config.ModeMainnet, "BSC_NODE_URL", admitted, false); err != nil {
			t.Fatalf("mainnet %s was refused: %v", admitted, err)
		}
	}
	if err := nodeTransportGate(config.ModeTestnet, "BSC_NODE_URL", "http://bsc-testnet.example.com", false); err != nil {
		t.Fatalf("testnet plaintext was refused: %v", err)
	}
	// L26-07: a door's -archive is a flag; recreating the api changes nothing.
	err := nodeTransportGate(config.ModeMainnet, "-archive", "http://archive.example.com/v1/key", false)
	if err == nil || !strings.HasSuffix(err.Error(), "run the command again with an https:// -archive") ||
		strings.Contains(err.Error(), "recreate") {
		t.Fatalf("a plaintext mainnet -archive: %v, want the command run again with an https:// -archive", err)
	}
	if err := nodeTransportGate(config.ModeMainnet, "ETHEREUM_NODE_URL", "http://203.0.113.7:8545", false); err == nil ||
		!strings.HasSuffix(err.Error(), "recreate the api with the new environment") {
		t.Fatalf("a plaintext mainnet node URL: %v, want the api recreated with the new environment", err)
	}
}

// Before the first request, on both paths that dial the node: the server's and the CLI's.
func TestMainnetRefusesAPlaintextBuiltinEVMNodeOnAPublicHost(t *testing.T) {
	const public = "http://node.example.invalid/v3/path-secret"
	for _, network := range []struct {
		setting   string
		configure func(*evmChain)
		add       func(*evmChain, Deps) error
		id        uuid.UUID
	}{
		{"ETHEREUM_NODE_URL", func(chain *evmChain) {
			chain.cfg.EthereumMnemonic, chain.cfg.EthereumNodeUrl, chain.cfg.EthereumRPS = mainnetTestMnemonic, public, 1
		}, (*evmChain).addEthereum, constants.GetEthereumBlockchainID(models.EthereumMainnet)},
		{"BSC_NODE_URL", func(chain *evmChain) {
			chain.cfg.BSCMnemonic, chain.cfg.BSCNodeUrl, chain.cfg.BSCRPS = mainnetTestMnemonic, public, 1
		}, (*evmChain).addBSC, constants.GetBSCBlockchainID(models.BSCMainnet)},
	} {
		chain := &evmChain{cfg: evmConfig{Mode: config.ModeMainnet}}
		network.configure(chain)
		err := network.add(chain, Deps{Context: context.Background(), DynamicEVMAdmissionTimeout: time.Second})
		want := "mainnet " + network.setting + " must be an https:// URL"
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "path-secret") ||
			!strings.Contains(err.Error(), "recreate the api with the new environment") {
			t.Fatalf("the server's start: %v, want %q and the recreate step", err, want)
		}

		t.Setenv(network.setting, public)
		_, _, err = TokenReaders(config.ModeMainnet)(context.Background(), network.id)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "path-secret") {
			t.Fatalf("the CLI's token reader: %v, want %q", err, want)
		}
	}
}

func TestBuiltinWrongChainNodeFailsBeforeCustodyMutation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var envelope struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil {
			t.Errorf("decode chain-ID request: %v", err)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(map[string]any{
			"jsonrpc": "2.0", "id": envelope.ID, "result": "0x1",
		}); err != nil {
			t.Errorf("encode chain-ID response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	tests := []struct {
		name         string
		blockchainID uuid.UUID
		configure    func(*evmChain)
		// The setting, what the node answered and the next step.
		refusal string
	}{
		{
			name: "ethereum", blockchainID: constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
			configure: func(chain *evmChain) {
				chain.cfg.EthereumMnemonic = dynamicTestMnemonic
				chain.cfg.EthereumNodeUrl = server.URL
				chain.cfg.EthereumRPS = 1
				chain.cfg.EtherscanBaseURL = "https://api.etherscan.io/v2/api"
			},
			refusal: "network eip155:11155111: the node at ETHEREUM_NODE_URL failed its chain id check: EVM RPC " +
				"chain ID 1 differs from configured 11155111; point ETHEREUM_NODE_URL at a reachable node of chain " +
				"11155111 and recreate the api with the new environment",
		},
		{
			name: "bsc", blockchainID: constants.GetBSCBlockchainID(models.BSCTestnet),
			configure: func(chain *evmChain) {
				chain.cfg.BSCMnemonic = dynamicTestMnemonic
				chain.cfg.BSCNodeUrl = server.URL
				chain.cfg.BSCRPS = 1
			},
			refusal: "network eip155:97: the node at BSC_NODE_URL failed its chain id check: EVM RPC chain ID 1 " +
				"differs from configured 97; point BSC_NODE_URL at a reachable node of chain 97 and recreate the api " +
				"with the new environment",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := &evmChain{}
			test.configure(chain)
			// Past the canonical gate, or Init refuses before the preflight under test.
			chain.cfg.CanonicalEnabled = true
			enabled, err := chain.Init(Deps{
				Context: context.Background(), Mode: config.ModeTestnet,
				DB: db, Repos: repositories.NewRepositories(db),
				DynamicEVMAdmissionTimeout: time.Second,
			})
			// Left out and reported, not fatal: the process keeps every other chain.
			if err != nil || enabled {
				t.Fatalf("wrong-chain node: enabled=%v err=%v, want the network left out", enabled, err)
			}
			failures := chain.NetworkFailures()
			if len(failures) != 1 || failures[0].Error() != test.refusal {
				t.Fatalf("recorded failures = %v, want %q", failures, test.refusal)
			}

			var bindingCount, metaCount, walletCount int64
			if err := db.Model(&models.ChainSignerBinding{}).
				Where("blockchain_id = ?", test.blockchainID).Count(&bindingCount).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&models.WalletMeta{}).
				Where("blockchain_id = ?", test.blockchainID).Count(&metaCount).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&models.Wallet{}).
				Joins("JOIN wallet_meta ON wallet_meta.id = wallets.meta_id").
				Where("wallet_meta.blockchain_id = ?", test.blockchainID).Count(&walletCount).Error; err != nil {
				t.Fatal(err)
			}
			if bindingCount != 0 || metaCount != 0 || walletCount != 0 {
				t.Fatalf("wrong-chain preflight mutated custody rows: bindings=%d metadata=%d wallets=%d",
					bindingCount, metaCount, walletCount)
			}
		})
	}
}

// A custody refusal is the network's own: it leaves out that network, writes nothing, and stops nothing else.
func TestABuiltinCustodyRefusalLeavesOutOnlyItsNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := &evmChain{cfg: evmConfig{
		CanonicalEnabled: true, EthereumMnemonic: mainnetTestMnemonic,
		EthereumNodeUrl: newBuiltinChainIDRPCServer(t, 1).URL, EthereumRPS: 1,
		BSCMnemonic: mainnetTestMnemonic, BSCNodeUrl: newBuiltinChainIDRPCServer(t, 56).URL, BSCRPS: 1,
	}}
	// BSC's binding is provisioned, as mainnet requires; Ethereum's is not.
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	address, path := deriveBuiltinBindingIdentity(t, bsc, "")
	now := time.Now().UTC()
	if err := db.Create(&models.ChainSignerBinding{
		BlockchainID: bsc, SignerProfile: bscEnvSignerProfile, DerivationScheme: "bip44",
		CoinType: int64(utils.EthereumCoinType), MainAddress: address, MainDerivationPath: path,
		ActivatedAt: now, CreatedBy: "test", ChangeReason: "provisioned", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("provision the BSC binding: %v", err)
	}

	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeMainnet,
		DB: db, Repos: repositories.NewRepositories(db),
		DynamicEVMAdmissionTimeout: time.Second,
	})
	if err != nil || !enabled {
		t.Fatalf("mainnet Init with one unbound network: enabled=%v err=%v, want BSC composed", enabled, err)
	}
	if got := chain.RuntimeBlockchainIDs(); len(got) != 1 || got[0] != bsc {
		t.Fatalf("runtime networks = %v, want only BSC", got)
	}
	failures := chain.NetworkFailures()
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "network eip155:1:") ||
		!strings.Contains(failures[0].Error(), "requires an explicitly provisioned mainnet signer binding") {
		t.Fatalf("failures = %v, want Ethereum left out for its custody refusal", failures)
	}
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	var metas int64
	if err := db.Model(&models.WalletMeta{}).Where("blockchain_id = ?", ethereum).Count(&metas).Error; err != nil {
		t.Fatal(err)
	}
	if metas != 0 {
		t.Fatalf("the refused network wrote %d wallet namespaces", metas)
	}
}

func TestBuiltinSignerBindingExactReplayUsesStableProfiles(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	tests := []struct {
		name         string
		blockchainID uuid.UUID
		profile      string
	}{
		{name: "ethereum", blockchainID: constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia), profile: ethereumEnvSignerProfile},
		{name: "bsc", blockchainID: constants.GetBSCBlockchainID(models.BSCTestnet), profile: bscEnvSignerProfile},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address, path := deriveBuiltinBindingIdentity(t, test.blockchainID, "binding-passphrase")
			for range 2 {
				if err := admitBuiltinEVMSignerBinding(
					context.Background(), db, config.ModeTestnet, test.blockchainID,
					test.profile, address, path,
				); err != nil {
					t.Fatalf("admit exact binding replay: %v", err)
				}
			}
			if err := admitBuiltinEVMSignerBinding(
				context.Background(), db, config.ModeMainnet, test.blockchainID,
				test.profile, address, path,
			); err != nil {
				t.Fatalf("admit exact pre-provisioned mainnet binding: %v", err)
			}

			var binding models.ChainSignerBinding
			if err := db.First(&binding, "blockchain_id = ?", test.blockchainID).Error; err != nil {
				t.Fatalf("load signer binding: %v", err)
			}
			if binding.SignerProfile != test.profile || binding.DerivationScheme != "bip44" ||
				binding.CoinType != int64(utils.EthereumCoinType) || binding.MainAddress != address ||
				binding.MainDerivationPath != path {
				t.Fatalf("unexpected built-in signer binding: %+v", binding)
			}
			for _, persisted := range []string{
				binding.SignerProfile, binding.MainAddress, binding.MainDerivationPath,
				binding.CreatedBy, binding.ChangeReason,
			} {
				if strings.Contains(persisted, dynamicTestMnemonic) || strings.Contains(persisted, "binding-passphrase") {
					t.Fatal("built-in signer secret was persisted")
				}
			}
		})
	}
}

func TestBuiltinSignerBindingMainnetRequiresExplicitRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	address, path := deriveBuiltinBindingIdentity(t, blockchainID, "")

	err := admitBuiltinEVMSignerBinding(
		context.Background(), db, config.ModeMainnet, blockchainID,
		ethereumEnvSignerProfile, address, path,
	)
	if err == nil {
		t.Fatal("mainnet auto-created a built-in signer binding")
	}
	// What to bind and where the statement is: public identities only.
	for _, want := range []string{
		"requires an explicitly provisioned mainnet signer binding", `derives main address "` + address + `"`,
		`at "` + path + `"`, `under signer profile "ethereum-env"`, "docs/runbooks/mainnet-launch-checklist.md section 4",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}
	var count int64
	if err := db.Model(&models.ChainSignerBinding{}).
		Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("mainnet built-in signer binding rows = %d, want 0", count)
	}
	if err := admitBuiltinEVMSignerBinding(
		context.Background(), db, config.Mode("invalid"), blockchainID,
		ethereumEnvSignerProfile, address, path,
	); err == nil {
		t.Fatal("invalid process mode auto-created a built-in signer binding")
	}
}

func TestBuiltinSignerBindingRejectsCustodyDriftAndFutureActivation(t *testing.T) {
	const derived = "<derived>"
	tests := []struct {
		name   string
		mutate func(*models.ChainSignerBinding)
		// The stored value against what this process derives, as the refusal names it.
		names string
	}{
		{name: "signer profile", mutate: func(binding *models.ChainSignerBinding) { binding.SignerProfile = "other-env" },
			names: `profile "other-env" != configured "bsc-env"`},
		{name: "main address", mutate: func(binding *models.ChainSignerBinding) {
			binding.MainAddress = "0x1111111111111111111111111111111111111111"
		}, names: `main address "0x1111111111111111111111111111111111111111" != derived "` + derived + `"`},
		{name: "derivation path", mutate: func(binding *models.ChainSignerBinding) { binding.MainDerivationPath = "m/44'/60'/0'/0/1" },
			names: `derivation path "m/44'/60'/0'/0/1" != derived "m/44'/60'/0'/0/0"`},
		{name: "coin type", mutate: func(binding *models.ChainSignerBinding) { binding.CoinType = 61 },
			names: "coin type 61 != configured 60"},
		{name: "derivation scheme", mutate: func(binding *models.ChainSignerBinding) { binding.DerivationScheme = "bip84" },
			names: `scheme "bip84" != configured "bip44"`},
		{name: "future activation", mutate: func(binding *models.ChainSignerBinding) { binding.ActivatedAt = time.Now().UTC().Add(time.Hour) },
			names: "signer binding is not active yet"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			blockchainID := constants.GetBSCBlockchainID(models.BSCMainnet)
			address, path := deriveBuiltinBindingIdentity(t, blockchainID, "")
			now := time.Now().UTC()
			binding := models.ChainSignerBinding{
				BlockchainID: blockchainID, SignerProfile: bscEnvSignerProfile,
				DerivationScheme: "bip44", CoinType: int64(utils.EthereumCoinType),
				MainAddress: address, MainDerivationPath: path,
				ActivatedAt: now, CreatedBy: "test", ChangeReason: "drift test", CreatedAt: now,
			}
			test.mutate(&binding)
			if err := db.Create(&binding).Error; err != nil {
				t.Fatalf("seed mismatched signer binding: %v", err)
			}

			err := admitBuiltinEVMSignerBinding(
				context.Background(), db, config.ModeMainnet, blockchainID,
				bscEnvSignerProfile, address, path,
			)
			if err == nil {
				t.Fatal("built-in signer binding drift was accepted")
			}
			want := []string{strings.ReplaceAll(test.names, derived, address)}
			if test.name != "future activation" {
				want = append(want, "docs/runbooks/mainnet-launch-checklist.md section 4")
			}
			for _, text := range want {
				if !strings.Contains(err.Error(), text) {
					t.Fatalf("refusal %q does not say %q", err, text)
				}
			}
		})
	}
}

// After the first start the wallet namespace exists too: the binding is still compared first and names each field,
// and a seed that is no valid phrase is refused by the seed rules, naming its setting, before anything derives.
func TestAPostLaunchSecretMistakeNamesItsSettingAndTheBoundTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	const reviewed = "reviewed-passphrase"
	bound, path := deriveBuiltinBindingIdentity(t, ethereum, reviewed)
	seedBuiltinEVMSignerBinding(t, db, ethereum, ethereumEnvSignerProfile, bound, path)
	start := func(mnemonic, passphrase string) error {
		t.Helper()
		chain := &evmChain{cfg: evmConfig{
			CanonicalEnabled: true, EthereumMnemonic: mnemonic, EthereumPassphrase: passphrase,
			EthereumNodeUrl: newBuiltinChainIDRPCServer(t, 1).URL, EthereumRPS: 1,
		}}
		t.Cleanup(func() { _ = chain.Close() })
		if _, err := chain.Init(Deps{
			Context: context.Background(), Mode: config.ModeMainnet,
			DB: db, Repos: repositories.NewRepositories(db), DynamicEVMAdmissionTimeout: time.Second,
		}); err != nil {
			t.Fatalf("mainnet Init: %v", err)
		}
		return errors.Join(chain.NetworkFailures()...)
	}
	if err := start(mainnetTestMnemonic, reviewed); err != nil {
		t.Fatalf("the reviewed secret was refused: %v", err)
	}
	var namespaces int64
	if err := db.Model(&models.WalletMeta{}).Where("blockchain_id = ?", ethereum).Count(&namespaces).Error; err != nil ||
		namespaces != 1 {
		t.Fatalf("the first start wrote %d wallet namespaces (%v), want 1", namespaces, err)
	}

	derived, _ := deriveBuiltinBindingIdentity(t, ethereum, "another-passphrase")
	last := mainnetTestMnemonic[strings.LastIndex(mainnetTestMnemonic, " ")+1:]
	misspelled := strings.TrimSuffix(mainnetTestMnemonic, last) + last[:len(last)-1]
	for mistake, scenario := range map[string]struct {
		mnemonic, passphrase string
		says                 []string
	}{
		"another passphrase": {mainnetTestMnemonic, "another-passphrase", []string{
			`main address "` + bound + `" != derived "` + derived + `"`,
			"from ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE",
			"recreate the api with the seed and passphrase that derive it",
			"docs/runbooks/mainnet-launch-checklist.md section 4",
		}},
		"a misspelled word": {misspelled, reviewed, []string{
			"ETHEREUM_WALLET_MNEMONIC is not a BIP39 seed phrase", "check the value in your secret manager",
		}},
	} {
		err := start(scenario.mnemonic, scenario.passphrase)
		if err == nil {
			t.Fatalf("%s: Ethereum composed", mistake)
		}
		for _, want := range scenario.says {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: refusal %q does not say %q", mistake, err, want)
			}
		}
	}
}

func TestBuiltinSignerBindingConcurrentAdmissionIsIdempotent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	address, path := deriveBuiltinBindingIdentity(t, blockchainID, "")

	const workers = 4
	start := make(chan struct{})
	errs := make(chan error, workers)
	for range workers {
		go func() {
			<-start
			errs <- admitBuiltinEVMSignerBinding(
				context.Background(), db, config.ModeTestnet, blockchainID,
				ethereumEnvSignerProfile, address, path,
			)
		}()
	}
	close(start)
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent built-in signer admission: %v", err)
		}
	}

	var count int64
	if err := db.Model(&models.ChainSignerBinding{}).
		Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("built-in signer binding count = %d, want 1", count)
	}
}

func TestBuiltinSignerAdmissionFailureDoesNotMutateWalletNamespace(t *testing.T) {
	tests := []struct {
		name         string
		blockchainID uuid.UUID
		numericID    int64
		configure    func(*evmChain, string)
		add          func(*evmChain, Deps) error
	}{
		{
			name: "ethereum", blockchainID: constants.GetEthereumBlockchainID(models.EthereumMainnet),
			numericID: 1,
			configure: func(chain *evmChain, nodeURL string) {
				chain.cfg.EthereumMnemonic = mainnetTestMnemonic
				chain.cfg.EthereumNodeUrl = nodeURL
				chain.cfg.EthereumRPS = 1
				chain.cfg.EtherscanBaseURL = "https://api.etherscan.io/v2/api"
			},
			add: (*evmChain).addEthereum,
		},
		{
			name: "bsc", blockchainID: constants.GetBSCBlockchainID(models.BSCMainnet),
			numericID: 56,
			configure: func(chain *evmChain, nodeURL string) {
				chain.cfg.BSCMnemonic = mainnetTestMnemonic
				chain.cfg.BSCNodeUrl = nodeURL
				chain.cfg.BSCRPS = 1
			},
			add: (*evmChain).addBSC,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := &evmChain{cfg: evmConfig{Mode: config.ModeMainnet}}
			test.configure(chain, newBuiltinChainIDRPCServer(t, test.numericID).URL)
			deps := Deps{
				Context: context.Background(), DB: db,
				Repos: repositories.NewRepositories(db),
			}
			if err := test.add(chain, deps); err == nil || !strings.Contains(err.Error(), "signer binding") {
				t.Fatalf("built-in mainnet startup without a signer binding: %v, want the binding refusal", err)
			}

			var metaCount, walletCount int64
			if err := db.Model(&models.WalletMeta{}).
				Where("blockchain_id = ?", test.blockchainID).Count(&metaCount).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&models.Wallet{}).
				Joins("JOIN wallet_meta ON wallet_meta.id = wallets.meta_id").
				Where("wallet_meta.blockchain_id = ?", test.blockchainID).Count(&walletCount).Error; err != nil {
				t.Fatal(err)
			}
			if metaCount != 0 || walletCount != 0 {
				t.Fatalf("failed admission mutated wallet namespace: metadata=%d wallets=%d", metaCount, walletCount)
			}
		})
	}
}

func newBuiltinChainIDRPCServer(t *testing.T, chainID int64) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil || envelope.Method != "eth_chainId" {
			http.Error(writer, "invalid JSON-RPC request", http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      envelope.ID,
			"result":  "0x" + strconv.FormatInt(chainID, 16),
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func deriveBuiltinBindingIdentity(t *testing.T, blockchainID uuid.UUID, passphrase string) (string, string) {
	t.Helper()
	generator := wallet.NewBIP44KeyGenerator(builtinTestMnemonic(blockchainID), passphrase)
	manager := evm_wallet.NewWalletManager(generator, nil, nil, blockchainID, utils.EthereumCoinType)
	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		t.Fatalf("derive built-in signer identity: %v", err)
	}
	return mainWallet.GetAddress().String(), generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0)
}

// Mainnet refuses the published test phrases, so a mainnet network derives from mainnetTestMnemonic.
func builtinTestMnemonic(blockchainID uuid.UUID) string {
	if blockchainID == constants.GetEthereumBlockchainID(models.EthereumMainnet) ||
		blockchainID == constants.GetBSCBlockchainID(models.BSCMainnet) {
		return mainnetTestMnemonic
	}
	return dynamicTestMnemonic
}

func seedBuiltinBindingNetworks(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(db)); err != nil {
		t.Fatalf("seed built-in networks: %v", err)
	}
}

func TestDynamicSignerBindingIsImmutableAndExact(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, 137)
	prepared := []preparedDynamicEVM{bindingFixture(blockchainID, "evm-hot-a", "0x1111111111111111111111111111111111111111")}

	if err := admitDynamicSignerBindings(context.Background(), db, config.ModeTestnet, prepared); err != nil {
		t.Fatalf("create signer binding: %v", err)
	}
	if err := admitDynamicSignerBindings(context.Background(), db, config.ModeTestnet, prepared); err != nil {
		t.Fatalf("replay signer binding: %v", err)
	}

	changed := append([]preparedDynamicEVM(nil), prepared...)
	changed[0].runtime.signer.id = "evm-hot-b"
	if err := admitDynamicSignerBindings(context.Background(), db, config.ModeTestnet, changed); err == nil {
		t.Fatal("signer profile drift was accepted")
	}
	if err := db.Model(&models.ChainSignerBinding{}).
		Where("blockchain_id = ?", blockchainID).
		Update("signer_profile", "evm-hot-b").Error; err == nil {
		t.Fatal("database allowed signer binding mutation")
	}
}

func TestDynamicSignerBindingMainnetRequiresExplicitRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, 8453)
	prepared := []preparedDynamicEVM{bindingFixture(blockchainID, "evm-hot-a", "0x2222222222222222222222222222222222222222")}

	if err := admitDynamicSignerBindings(context.Background(), db, config.ModeMainnet, prepared); err == nil {
		t.Fatal("mainnet auto-created a signer binding")
	}
	var count int64
	if err := db.Model(&models.ChainSignerBinding{}).Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("mainnet signer binding rows = %d, want 0", count)
	}
}

func TestDynamicSignerBindingsAreAtomicAndRejectWalletNamespaceDrift(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	firstID := seedDynamicBindingNetwork(t, db, 42161)
	secondID := seedDynamicBindingNetwork(t, db, 10)
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: uuid.New(), BlockchainID: secondID,
		MainWallet: "0x9999999999999999999999999999999999999999",
	}).Error; err != nil {
		t.Fatal(err)
	}
	prepared := []preparedDynamicEVM{
		bindingFixture(firstID, "evm-hot-a", "0x3333333333333333333333333333333333333333"),
		bindingFixture(secondID, "evm-hot-b", "0x4444444444444444444444444444444444444444"),
	}
	err := admitDynamicSignerBindings(context.Background(), db, config.ModeTestnet, prepared)
	if err == nil {
		t.Fatal("wallet namespace drift was accepted")
	}
	// Both public addresses, the profile and the next step.
	for _, want := range []string{
		`derived under main address "0x9999999999999999999999999999999999999999"`,
		`signer profile "evm-hot-b" derives "0x4444444444444444444444444444444444444444"`,
		"recreate the api with the seed and passphrase that derive the stored one",
		"docs/runbooks/mainnet-launch-checklist.md section 4",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}
	var count int64
	if err := db.Model(&models.ChainSignerBinding{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("partial signer bindings persisted = %d, want 0", count)
	}
}

func TestDynamicSignerBindingConcurrentAdmissionIsIdempotent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, 137)
	prepared := []preparedDynamicEVM{bindingFixture(
		blockchainID, "evm-hot-a", "0x5555555555555555555555555555555555555555",
	)}

	const workers = 4
	var start sync.WaitGroup
	start.Add(1)
	errs := make(chan error, workers)
	for range workers {
		go func() {
			start.Wait()
			errs <- admitDynamicSignerBindings(context.Background(), db, config.ModeTestnet, prepared)
		}()
	}
	start.Done()
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent signer admission: %v", err)
		}
	}

	var count int64
	if err := db.Model(&models.ChainSignerBinding{}).
		Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("signer binding count = %d, want 1", count)
	}
}

func TestDynamicSignerBindingRejectsFutureActivation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, 137)
	prepared := []preparedDynamicEVM{bindingFixture(
		blockchainID, "evm-hot-a", "0x6666666666666666666666666666666666666666",
	)}
	future := time.Now().UTC().Add(time.Hour)
	if err := db.Create(&models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "evm-hot-a",
		DerivationScheme: "bip44", CoinType: 60,
		MainAddress:        "0x6666666666666666666666666666666666666666",
		MainDerivationPath: "m/44'/60'/0'/0/0",
		ActivatedAt:        future, CreatedBy: "test", ChangeReason: "future activation test",
		CreatedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := admitDynamicSignerBindings(context.Background(), db, config.ModeMainnet, prepared); err == nil {
		t.Fatal("future signer binding was accepted")
	}
}

func bindingFixture(blockchainID uuid.UUID, profile, address string) preparedDynamicEVM {
	return preparedDynamicEVM{
		runtime: dynamicEVMRuntime{
			blockchainID: blockchainID, slip44: 60,
			signer: resolvedDynamicSigner{id: profile},
		},
		mainAddress: address, mainDerivationPath: "m/44'/60'/0'/0/0",
	}
}

func seedDynamicBindingNetwork(t *testing.T, db *gorm.DB, chainID int64) uuid.UUID {
	t.Helper()
	code := "evm-" + strconv.FormatInt(chainID, 10)
	coinID := constants.DeriveCoinID(code + "-native")
	logicalID := constants.DeriveChainID(code)
	blockchainID := constants.DeriveBlockchainID(code)
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: code + "-native", Name: code, Symbol: "T", IsActive: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: logicalID, Code: code, Name: code, Symbol: "T",
		NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: logicalID, Name: code, Symbol: "T", Network: "EVM",
	}).Error; err != nil {
		t.Fatal(err)
	}
	return blockchainID
}
