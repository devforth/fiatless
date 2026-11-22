package runtimeconfig

import (
	"bytes"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func TestDynamicProfileCatalogResolvesOnlyDeploymentOwnedSelection(t *testing.T) {
	t.Setenv("POLYGON_SIGNER_MNEMONIC", "test test test test test test test test test test test junk")
	t.Setenv("POLYGON_RPC_URL", "https://polygon-rpc.example.com/v2/credential")
	t.Setenv("POLYGON_INDEXER_KEY", "indexer-secret")

	catalog, err := ParseDynamicProfileCatalog(
		`[
			{"id":"polygon-signer","environment":"testnet","mnemonic_env":"POLYGON_SIGNER_MNEMONIC"},
			{"id":"unused-signer","environment":"testnet","mnemonic_env":"UNRESOLVED_UNUSED_MNEMONIC"}
		]`,
		`[{"id":"polygon-node","environment":"testnet","chain_id":137,"provider":"approved-rpc","rpc_url_env":"POLYGON_RPC_URL","rps":10}]`,
		`[{"id":"polygon-indexer","environment":"testnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"POLYGON_INDEXER_KEY","rps":2}]`,
		false,
	)
	if err != nil {
		t.Fatalf("parse catalog: %v", err)
	}

	resolved, err := catalog.Resolve("testnet", 137, "polygon-signer", "polygon-node", "polygon-indexer")
	if err != nil {
		t.Fatalf("resolve selected profiles: %v", err)
	}
	if resolved.Signer.ID != "polygon-signer" || resolved.Node.Provider != "approved-rpc" ||
		resolved.Indexer.BaseURL != "https://api.etherscan.io/v2/api" ||
		resolved.Indexer.APIKeyEnv != "POLYGON_INDEXER_KEY" ||
		resolved.Node.AllowPrivate || resolved.Indexer.AllowPrivate {
		t.Fatalf("resolved profiles = %#v", resolved)
	}
}

func TestDynamicNodeProfilesRequireHTTPAndHTTPSOnly(t *testing.T) {
	t.Setenv("NODE_SIGNER_MNEMONIC", "test test test test test test test test test test test junk")
	t.Setenv("NODE_INDEXER_KEY", "secret")
	for _, test := range []struct {
		name        string
		environment string
		rpcURL      string
	}{
		{name: "testnet websocket", environment: DynamicEnvironmentTestnet, rpcURL: "ws://rpc.example.com"},
		{name: "testnet secure websocket", environment: DynamicEnvironmentTestnet, rpcURL: "wss://rpc.example.com"},
		{name: "mainnet plaintext", environment: DynamicEnvironmentMainnet, rpcURL: "http://rpc.example.com"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NODE_RPC_URL", test.rpcURL)
			catalog, err := ParseDynamicProfileCatalog(
				`[{"id":"signer","environment":"`+test.environment+`","mnemonic_env":"NODE_SIGNER_MNEMONIC"}]`,
				`[{"id":"node","environment":"`+test.environment+`","chain_id":137,"provider":"approved-rpc","rpc_url_env":"NODE_RPC_URL","rps":10}]`,
				`[{"id":"indexer","environment":"`+test.environment+`","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"NODE_INDEXER_KEY","rps":2}]`,
				false,
			)
			if err != nil {
				t.Fatalf("parse profile catalog: %v", err)
			}
			if _, err := catalog.Resolve(test.environment, 137, "signer", "node", "indexer"); err == nil {
				t.Fatal("unsafe node scheme was accepted")
			}
		})
	}
}

func TestDynamicProfileCatalogPropagatesPrivateEndpointApproval(t *testing.T) {
	t.Setenv("PRIVATE_SIGNER", "test test test test test test test test test test test junk")
	t.Setenv("PRIVATE_RPC", "http://127.0.0.1:8545")
	t.Setenv("PRIVATE_INDEXER_KEY", "secret")
	catalog, err := ParseDynamicProfileCatalog(
		`[{"id":"signer","environment":"testnet","mnemonic_env":"PRIVATE_SIGNER"}]`,
		`[{"id":"node","environment":"testnet","chain_id":137,"provider":"approved-rpc","rpc_url_env":"PRIVATE_RPC","rps":10}]`,
		`[{"id":"indexer","environment":"testnet","provider":"etherscan_v2","base_url":"http://127.0.0.1:8080/api","api_key_env":"PRIVATE_INDEXER_KEY","rps":2}]`,
		true,
	)
	if err != nil {
		t.Fatalf("parse private profile catalog: %v", err)
	}
	resolved, err := catalog.Resolve("testnet", 137, "signer", "node", "indexer")
	if err != nil {
		t.Fatalf("resolve private profile catalog: %v", err)
	}
	if !resolved.Node.AllowPrivate || !resolved.Indexer.AllowPrivate {
		t.Fatalf("private endpoint approval was not propagated: %#v", resolved)
	}
}

func TestDynamicProfileCatalogRejectsCrossEnvironmentAndChainSelection(t *testing.T) {
	t.Setenv("MAINNET_SIGNER_MNEMONIC", "test test test test test test test test test test test junk")
	t.Setenv("MAINNET_RPC_URL", "https://rpc.example.com")
	t.Setenv("MAINNET_INDEXER_KEY", "secret")
	catalog, err := ParseDynamicProfileCatalog(
		`[{"id":"main-signer","environment":"mainnet","mnemonic_env":"MAINNET_SIGNER_MNEMONIC"}]`,
		`[{"id":"main-node","environment":"mainnet","chain_id":137,"provider":"approved-rpc","rpc_url_env":"MAINNET_RPC_URL","rps":10}]`,
		`[{"id":"main-indexer","environment":"mainnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"MAINNET_INDEXER_KEY","rps":2}]`,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		environment string
		chainID     int64
	}{
		{name: "environment", environment: "testnet", chainID: 137},
		{name: "chain", environment: "mainnet", chainID: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := catalog.Resolve(tc.environment, tc.chainID, "main-signer", "main-node", "main-indexer"); err == nil {
				t.Fatal("incompatible profile selection was accepted")
			}
		})
	}
}

// The release contract finds a seed by its variable's suffix; testnet only warns.
func TestAMainnetSignerProfileNamesItsSeedVariablesAsSecrets(t *testing.T) {
	var logged bytes.Buffer
	previous, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	// SetDefault also routes the log package into the buffer; put both back.
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(os.Stderr); log.SetFlags(flags) })
	for _, tc := range []struct{ environment, mnemonicEnv, passphraseEnv, want string }{
		{"mainnet", "POLYGON_WALLET_MNEMONIC", "POLYGON_WALLET_PASSPHRASE", ""},
		{"mainnet", "POLYGON_WALLET_MNEMONIC", "", ""},
		{"mainnet", "POLYGON_SEED_WORDS", "", `EVM dynamic signer profile "signer": mnemonic_env ` +
			`POLYGON_SEED_WORDS must end in _MNEMONIC, so the release contract treats it as a secret; rename the ` +
			`variable and set mnemonic_env to the new name in EVM_DYNAMIC_SIGNER_PROFILES_JSON`},
		{"mainnet", "POLYGON_WALLET_MNEMONIC", "POLYGON_WALLET_WORDS", `EVM dynamic signer profile "signer": ` +
			`passphrase_env POLYGON_WALLET_WORDS must end in _PASSPHRASE, so the release contract treats it as a ` +
			`secret; rename the variable and set passphrase_env to the new name in EVM_DYNAMIC_SIGNER_PROFILES_JSON`},
		{"testnet", "POLYGON_SEED_WORDS", "POLYGON_WALLET_WORDS", ""},
	} {
		logged.Reset()
		signer := fmt.Sprintf(`[{"id":"signer","environment":%q,"mnemonic_env":%q,"passphrase_env":%q}]`,
			tc.environment, tc.mnemonicEnv, tc.passphraseEnv)
		if tc.passphraseEnv == "" {
			signer = fmt.Sprintf(`[{"id":"signer","environment":%q,"mnemonic_env":%q}]`, tc.environment, tc.mnemonicEnv)
		}
		_, err := ParseDynamicProfileCatalog(signer, "", "", false)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Fatalf("%s %s/%s: parse error = %v, want %q", tc.environment, tc.mnemonicEnv, tc.passphraseEnv, err, tc.want)
		}
		warnings := strings.Count(logged.String(), "level=WARN")
		if tc.environment == "testnet" && (warnings != 2 || !strings.Contains(logged.String(), "POLYGON_SEED_WORDS") ||
			!strings.Contains(logged.String(), "POLYGON_WALLET_WORDS")) || tc.environment == "mainnet" && warnings != 0 {
			t.Fatalf("%s %s/%s: logged %q", tc.environment, tc.mnemonicEnv, tc.passphraseEnv, logged.String())
		}
	}
}

// L27-28: config resolves NAME_FILE only for an endpoint name ending in _URL, so a node profile's variable must end so
// on mainnet; testnet only warns.
func TestAMainnetNodeProfileNamesItsEndpointVariableAsAnEndpoint(t *testing.T) {
	var logged bytes.Buffer
	previous, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(os.Stderr); log.SetFlags(flags) })
	for _, tc := range []struct{ environment, rpcURLEnv, want string }{
		{"mainnet", "BASE_EVM_RPC_URL", ""},
		{"mainnet", "BASE_RPC", `EVM dynamic node profile "node": rpc_url_env BASE_RPC must end in _URL, so the ` +
			`release contract checks it as an endpoint and BASE_RPC_FILE can hold it; rename the variable and set ` +
			`rpc_url_env to the new name in EVM_DYNAMIC_NODE_PROFILES_JSON`},
		{"testnet", "BASE_RPC", ""},
	} {
		logged.Reset()
		_, err := ParseDynamicProfileCatalog("", fmt.Sprintf(`[{"id":"node","environment":%q,"chain_id":8453,`+
			`"provider":"approved-rpc","rpc_url_env":%q,"rps":10}]`, tc.environment, tc.rpcURLEnv), "", false)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Fatalf("%s %s: parse error = %v, want %q", tc.environment, tc.rpcURLEnv, err, tc.want)
		}
		warned := strings.Count(logged.String(), "level=WARN") == 1 && strings.Contains(logged.String(), "BASE_RPC_FILE")
		if warned != (tc.environment == "testnet") {
			t.Fatalf("%s %s: logged %q", tc.environment, tc.rpcURLEnv, logged.String())
		}
	}
}

func TestDynamicProfileCatalogRejectsUnsafeIndexerAndStrictJSON(t *testing.T) {
	for name, indexers := range map[string]string{
		"websocket": `[{"id":"idx","environment":"testnet","provider":"etherscan_v2","base_url":"wss://indexer.example.com","api_key_env":"INDEXER_KEY","rps":2}]`,
		"private":   `[{"id":"idx","environment":"testnet","provider":"etherscan_v2","base_url":"https://127.0.0.1/api","api_key_env":"INDEXER_KEY","rps":2}]`,
		"unknown":   `[{"id":"idx","environment":"testnet","provider":"etherscan_v2","base_url":"https://indexer.example.com","api_key_env":"INDEXER_KEY","rps":2,"extra":true}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseDynamicProfileCatalog("", "", indexers, false); err == nil {
				t.Fatal("unsafe catalog was accepted")
			}
		})
	}
}

// DES-196: netip calls an IPv4-compatible and a site-local IPv6 literal global unicast; admission refuses them as the
// restricted dial does, and still admits a public literal.
func TestAdmissionRefusesTheIPLiteralsTheRestrictedDialRefuses(t *testing.T) {
	for _, kind := range []DynamicServiceKind{DynamicServiceNode, DynamicServiceIndexer} {
		for _, host := range []string{"[::127.0.0.1]", "[fec0::1]"} {
			err := ValidateDynamicServiceURL("https://"+host+"/rpc", DynamicEnvironmentTestnet, false, kind)
			if err == nil || !strings.Contains(err.Error(), "requires explicit private-endpoint approval") {
				t.Fatalf("service %d at %s = %v, want it refused as non-public", kind, host, err)
			}
		}
		if err := ValidateDynamicServiceURL("https://8.8.8.8/rpc", DynamicEnvironmentTestnet, false, kind); err != nil {
			t.Fatalf("service %d at a public literal = %v, want it admitted", kind, err)
		}
	}
}

// A value pasted into a catalog setting by mistake: refused by the setting's name and next step, never json's text.
func TestAPastedCatalogIsRefusedByItsNameNeverQuoted(t *testing.T) {
	parsers := map[string]func(string) error{
		"EVM_DYNAMIC_SIGNER_PROFILES_JSON": func(v string) error {
			_, err := ParseDynamicProfileCatalog(v, "", "", false)
			return err
		},
		"EVM_DYNAMIC_NODE_PROFILES_JSON": func(v string) error {
			_, err := ParseDynamicProfileCatalog("", v, "", false)
			return err
		},
		"EVM_DYNAMIC_INDEXER_PROFILES_JSON": func(v string) error {
			_, err := ParseDynamicProfileCatalog("", "", v, false)
			return err
		},
	}
	for _, pasted := range []string{"ZZ25PASTEDKEY0123456789abcdef", "2525839104729384710", `[{"id":"x","zz25key":1}]`} {
		for setting, parse := range parsers {
			err := parse(pasted)
			if err == nil || !strings.HasPrefix(err.Error(), setting+" is not ") ||
				!strings.HasSuffix(err.Error(), ": correct it and recreate the api with the new environment") ||
				strings.Contains(strings.ToLower(err.Error()), "zz25") || strings.Contains(err.Error(), "2525839") ||
				strings.Contains(err.Error(), "'Z'") ||
				pasted[0] == 'Z' && !strings.Contains(err.Error(), " is not valid JSON (it breaks at byte 1)") {
				t.Errorf("%s=%s: %v, want a refusal naming %s and the next step, quoting nothing", setting, pasted, err,
					setting)
			}
		}
	}
}

func TestDynamicProfileResolutionErrorsDoNotExposeSecrets(t *testing.T) {
	const mnemonic = "sensitive mnemonic words must never appear"
	t.Setenv("SAFE_MNEMONIC", mnemonic)
	t.Setenv("SAFE_RPC", "https://rpc.example.com/credential-value")
	t.Setenv("SAFE_INDEXER_KEY", "sensitive-indexer-key")
	catalog, err := ParseDynamicProfileCatalog(
		`[{"id":"safe-signer","environment":"testnet","mnemonic_env":"SAFE_MNEMONIC"}]`,
		`[{"id":"safe-node","environment":"testnet","chain_id":137,"provider":"approved-rpc","rpc_url_env":"SAFE_RPC","rps":10}]`,
		`[{"id":"safe-indexer","environment":"testnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"SAFE_INDEXER_KEY","rps":2}]`,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = catalog.Resolve("testnet", 10, "safe-signer", "safe-node", "safe-indexer")
	if err == nil {
		t.Fatal("chain mismatch was accepted")
	}
	for _, secret := range []string{mnemonic, "credential-value", "sensitive-indexer-key"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error exposes secret %q: %v", secret, err)
		}
	}
}

func TestReservedBuiltinEVMChainIDs(t *testing.T) {
	for _, chainID := range []int64{1, 56, 97, 11155111} {
		if !IsReservedBuiltinEVMChainID(chainID) {
			t.Fatalf("built-in chain ID %d is not reserved", chainID)
		}
	}
	if IsReservedBuiltinEVMChainID(137) {
		t.Fatal("dynamic chain ID 137 is unexpectedly reserved")
	}
}

func TestANodeProfileCarriesItsScannerPrefetchDepth(t *testing.T) {
	t.Setenv("DEPTH_SIGNER", "test test test test test test test test test test test junk")
	t.Setenv("DEPTH_RPC", "https://rpc.example.com")
	t.Setenv("DEPTH_INDEXER_KEY", "secret")
	parse := func(depth string) (*DynamicProfileCatalog, error) {
		return ParseDynamicProfileCatalog(
			`[{"id":"signer","environment":"testnet","mnemonic_env":"DEPTH_SIGNER"}]`,
			`[{"id":"node","environment":"testnet","chain_id":42161,"provider":"approved-rpc","rpc_url_env":"DEPTH_RPC","rps":25,"scanner_prefetch_depth":`+depth+`}]`,
			`[{"id":"indexer","environment":"testnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"DEPTH_INDEXER_KEY","rps":2}]`,
			false,
		)
	}
	catalog, err := parse("24")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := catalog.Resolve("testnet", 42161, "signer", "node", "indexer")
	if err != nil || resolved.Node.ScannerPrefetchDepth != 24 {
		t.Fatalf("resolved node = %+v, %v; want scanner prefetch depth 24", resolved.Node, err)
	}
	for _, depth := range []string{"-1", "65"} {
		if _, err := parse(depth); err == nil || !strings.Contains(err.Error(), "scanner prefetch depth") {
			t.Fatalf("scanner prefetch depth %s: err = %v", depth, err)
		}
	}
}
