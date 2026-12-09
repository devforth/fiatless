package chains

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

func TestTronTransportGateRefusesTheKeyOnAnInsecureChannel(t *testing.T) {
	t.Parallel()
	// Every mode: the key is on the wire wherever the process runs.
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		err := tronTransportGate(mode, "TRON_NODE_ADDRESS", "127.0.0.1:50051", false, "secret-key")
		if err == nil {
			t.Fatalf("%s: the API key was accepted on a plaintext channel", mode)
		}
		if !strings.Contains(err.Error(), "TRON_API_KEY") ||
			!strings.Contains(err.Error(), "cleartext") || !strings.Contains(err.Error(), "recreate the api") {
			t.Fatalf("%s: refusal does not name the credential and the next step: %v", mode, err)
		}
		if err := tronTransportGate(
			mode, "TRON_NODE_ADDRESS", "grpc.trongrid.io:50051", true, "secret-key",
		); err != nil {
			t.Fatalf("%s: a TLS channel with a key was refused: %v", mode, err)
		}
	}
}

// gRPC refuses a name outside [0-9a-z-_.] on every call and drops its reserved names unsent; the value is never echoed.
func TestTronKeyHeaderMustBeOneAGRPCCallCarries(t *testing.T) {
	t.Parallel()
	for _, admitted := range []string{"", "TRON-PRO-API-KEY", "x-token", "Authorization", "x_api.key"} {
		if err := tronKeyHeaderGate(admitted); err != nil {
			t.Fatalf("TRON_API_KEY_HEADER=%q was refused: %v", admitted, err)
		}
	}
	for _, refused := range []string{
		"x token", "x-token:", "grpc-key", "key-bin", "content-type", "User-Agent", "te", ":authority", "x-tokén",
		"key-9f2c 1b",
	} {
		err := tronKeyHeaderGate(refused)
		if err == nil || !strings.HasPrefix(err.Error(), "TRON_API_KEY_HEADER is not a header name") ||
			!strings.Contains(err.Error(), "recreate the api with the new environment") ||
			strings.Contains(err.Error(), "9f2c") {
			t.Fatalf("TRON_API_KEY_HEADER=%q gave %v, want a refusal naming the setting and the next step only", refused, err)
		}
	}
}

// Unset is TronGrid's header; a name no gRPC call can carry leaves Tron out before any dial.
func TestATronKeyHeaderNoCallCanCarryLeavesTronOutBeforeAnyDial(t *testing.T) {
	t.Parallel()
	for header, refused := range map[string]bool{"": false, "x token": true} {
		chain := &tronChain{}
		environment := map[string]string{"TRON_WALLET_MNEMONIC": tronCompositionMnemonic}
		if header != "" {
			environment["TRON_API_KEY_HEADER"] = header
		}
		if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
			Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
		}); err != nil {
			t.Fatalf("process Tron configuration: %v", err)
		}
		enabled, err := chain.Init(Deps{Context: context.Background(), Mode: config.ModeTestnet})
		t.Cleanup(func() { _ = chain.Close() })
		if !refused {
			if !enabled || err != nil || chain.cfg.NodeAPIKeyHeader != "TRON-PRO-API-KEY" {
				t.Fatalf("unset: Init = (%v, %v), header %q, want TronGrid's TRON-PRO-API-KEY", enabled, err,
					chain.cfg.NodeAPIKeyHeader)
			}
			continue
		}
		if enabled || err == nil || !strings.Contains(err.Error(), "TRON_API_KEY_HEADER") || chain.grpcClient != nil {
			t.Fatalf("Init = (%v, %v), dialed %v: want Tron left out before any dial, naming TRON_API_KEY_HEADER",
				enabled, err, chain.grpcClient != nil)
		}
	}
}

func TestTronTransportGateRequiresTLSForPublicMainnetGRPC(t *testing.T) {
	t.Parallel()
	// TronGrid's plaintext port.
	err := tronTransportGate(config.ModeMainnet, "TRON_SOLIDITY_NODE_ADDRESS", "grpc.trongrid.io:50051", false, "")
	if err == nil {
		t.Fatal("mainnet accepted plaintext gRPC to a public endpoint")
	}
	// The setting, never its value: an address pasted wrong may be a key.
	if !strings.Contains(err.Error(), "TRON_NODE_TLS=true") || !strings.Contains(err.Error(), "TRON_SOLIDITY_NODE_ADDRESS") ||
		!strings.Contains(err.Error(), "recreate the api") || strings.Contains(err.Error(), "grpc.trongrid.io") {
		t.Fatalf("refusal names neither the fix nor the setting, or quotes the endpoint: %v", err)
	}

	if err := tronTransportGate(
		config.ModeMainnet, "TRON_NODE_ADDRESS", "grpc.trongrid.io:50051", true, "",
	); err != nil {
		t.Fatalf("mainnet over TLS was refused: %v", err)
	}
	if err := tronTransportGate(
		config.ModeTestnet, "TRON_NODE_ADDRESS", "grpc.nile.trongrid.io:50051", false, "",
	); err != nil {
		t.Fatalf("testnet plaintext was refused: %v", err)
	}
	for _, local := range []string{
		"127.0.0.1:50051", "127.0.0.2:50051", "localhost:50051", "LOCALHOST:50051", "10.0.3.9:50051",
		"192.168.1.20:50051", "[::1]:50051",
	} {
		if err := tronTransportGate(config.ModeMainnet, "TRON_NODE_ADDRESS", local, false, ""); err != nil {
			t.Fatalf("a local mainnet node at %s was refused: %v", local, err)
		}
	}
	// A name is resolved elsewhere: only the literal localhost stays on the host.
	for _, remote := range []string{
		"tron-node.internal:50051", "203.0.113.7:50051", "grpc.example.test:50051",
		"node.localhost:50051", "LOCALHOST.:50051",
	} {
		if err := tronTransportGate(
			config.ModeMainnet, "TRON_NODE_ADDRESS", remote, false, "",
		); err == nil {
			t.Fatalf("a mainnet plaintext endpoint at %s was accepted", remote)
		}
	}
}

// The EVM node rule for Tronscan, which receives TRONSCAN_API_KEY with every request.
func TestMainnetTronscanMustBeHTTPSUnlessLocal(t *testing.T) {
	t.Parallel()
	for _, admitted := range []string{
		"https://apilist.tronscanapi.com", "https://tronscan.internal:8443/base",
		"http://127.0.0.1:9000", "http://localhost:9000", "http://10.0.3.9", "http://[::1]:9000",
	} {
		if err := tronscanTransportGate(config.ModeMainnet, admitted); err != nil {
			t.Fatalf("mainnet refused TRONSCAN_BASE_URL=%s: %v", admitted, err)
		}
	}
	for _, refused := range []string{
		"http://apilist.tronscanapi.com", "http://203.0.113.7:9000", "http://tronscan.internal",
		"http://node.localhost:9000", "apilist.tronscanapi.com", "ftp://127.0.0.1/", "https://",
		// The one rule for every node, index and explorer URL: no key in a query over plain http.
		"http://10.0.3.9/?apikey=query-secret",
	} {
		err := tronscanTransportGate(config.ModeMainnet, refused)
		if err == nil || !strings.Contains(err.Error(), "mainnet TRONSCAN_BASE_URL must be an https:// URL") ||
			!strings.Contains(err.Error(), "recreate the api with the new environment") ||
			strings.Contains(err.Error(), "query-secret") {
			t.Fatalf("mainnet TRONSCAN_BASE_URL=%s gave %v, want a refusal naming the setting", refused, err)
		}
	}
	if err := tronscanTransportGate(config.ModeTestnet, "http://nileapi.tronscan.org"); err != nil {
		t.Fatalf("testnet refused a plain http Tronscan: %v", err)
	}
}

// Before any dial, mainnet leaves Tron out for it, naming the setting and never the URL or key.
func TestMainnetTronIsLeftOutForAPlainHTTPTronscan(t *testing.T) {
	t.Parallel()
	chain := &tronChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
			"TRON_WALLET_MNEMONIC": mainnetTestMnemonic, "TRON_NODE_TLS": "true",
			"TRONSCAN_BASE_URL": "http://key-in-host.example/secret-path", "TRONSCAN_API_KEY": "key-secret",
		}),
	}); err != nil {
		t.Fatalf("process Tron configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{Context: context.Background(), Mode: config.ModeMainnet})
	if enabled || err == nil || !strings.Contains(err.Error(), "TRONSCAN_BASE_URL") || chain.grpcClient != nil {
		t.Fatalf("Init = (%v, %v), dialed %v: want Tron left out before any dial, naming TRONSCAN_BASE_URL",
			enabled, err, chain.grpcClient != nil)
	}
	for _, private := range []string{"key-in-host", "secret-path", "key-secret"} {
		if strings.Contains(err.Error(), private) {
			t.Fatalf("the refusal quotes %q: %v", private, err)
		}
	}
}

// A depth is read as written, the same in both modes: a base-0 parser seeds 031 as 25. Outside the runtime's 1..10000
// it is refused by name here, not by the runtime's unnamed text, and unset it seeds 25.
func TestTronConfirmationDepthsAreReadAsPlainDecimals(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		depth string
		// Empty composes at seeds.
		refused string
		seeds   int64
	}{
		{"unset", "", "", 25},
		{"at the floor", "1", "", 1},
		{"at the ceiling", "10000", "", 10000},
		{"zero", "0", "TRON_CANONICAL_CONFIRMATIONS is outside 1..10000", 0},
		{"above the ceiling", "10001", "TRON_CANONICAL_CONFIRMATIONS is outside 1..10000", 0},
		{"a leading zero", "031", `TRON_CANONICAL_CONFIRMATIONS is not a plain decimal number`, 0},
		{"hex", "0x19", `TRON_CANONICAL_CONFIRMATIONS is not a plain decimal number`, 0},
	} {
		for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
			t.Run(string(mode)+" "+scenario.name, func(t *testing.T) {
				db := testutil.NewPostgresDB(t)
				seedBuiltinBindingNetworks(t, db)
				reference, network := tronruntime.NileReference, constants.GetTronBlockchainID(models.TronTestnetNile)
				if mode == config.ModeMainnet {
					reference, network = tronruntime.MainnetReference, constants.GetTronBlockchainID(models.TronMainnet)
				}
				var settings map[string]string
				if scenario.depth != "" {
					settings = map[string]string{"TRON_CANONICAL_CONFIRMATIONS": scenario.depth}
				}
				chain := loadTronChain(t, db, startTronNode(t, reference, false), settings, mode)
				t.Cleanup(func() { _ = chain.Close() })
				if mode == config.ModeMainnet {
					seedSignerBinding(t, db, network, chain)
				}
				err := chain.Provision(context.Background())
				depth, seeded := storedConfirmationDepth(t, db, network)
				if scenario.refused == "" {
					if err != nil || depth != scenario.seeds {
						t.Fatalf("Provision = %v with policy %d (seeded %v), want Tron composed at %d",
							err, depth, seeded, scenario.seeds)
					}
					return
				}
				// A refused value is named, never quoted: a digits-only key pasted there would read as one.
				if err == nil || !strings.Contains(err.Error(), scenario.refused) ||
					!strings.Contains(err.Error(), "recreate the api with the new environment") ||
					strings.Contains(err.Error(), "="+scenario.depth) {
					t.Fatalf("Provision = %v, want a refusal saying %q", err, scenario.refused)
				}
				if seeded {
					t.Fatalf("refused, yet the policy was seeded at %d", depth)
				}
			})
		}
	}
}

// A depth changed after seeding seeds nothing and is not compared with the stored policy, in either mode.
func TestAChangedTronDepthLeavesTheStoredPolicyAlone(t *testing.T) {
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		reference, network := tronruntime.NileReference, constants.GetTronBlockchainID(models.TronTestnetNile)
		if mode == config.ModeMainnet {
			reference, network = tronruntime.MainnetReference, constants.GetTronBlockchainID(models.TronMainnet)
		}
		node := startTronNode(t, reference, false)
		start := func(depth string) string {
			t.Helper()
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			chain := loadTronChain(t, db, node, map[string]string{"TRON_CANONICAL_CONFIRMATIONS": depth}, mode)
			t.Cleanup(func() { _ = chain.Close() })
			if err := chain.Provision(context.Background()); err != nil {
				t.Fatalf("%s depth %s: Provision = %v", mode, depth, err)
			}
			return logs.String()
		}
		if mode == config.ModeMainnet {
			binder := loadTronChain(t, db, node, nil, mode)
			t.Cleanup(func() { _ = binder.Close() })
			seedSignerBinding(t, db, network, binder)
		}
		start("25")
		if logged := start("27"); strings.Contains(logged, "confirmation policy") {
			t.Fatalf("%s compared a changed depth with the stored policy:\n%s", mode, logged)
		}
		if depth, _ := storedConfirmationDepth(t, db, network); depth != 25 {
			t.Fatalf("%s: the changed depth rewrote the stored policy to %d", mode, depth)
		}
	}
}
