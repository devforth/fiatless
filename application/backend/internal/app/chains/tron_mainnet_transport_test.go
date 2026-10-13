package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

func TestTronTransportGateRefusesTheKeyOnAnInsecureChannel(t *testing.T) {
	// Every mode: the key is on the wire wherever the process runs.
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		err := tronTransportGate(mode, "127.0.0.1:50051", false, "secret-key")
		if err == nil {
			t.Fatalf("%s: the API key was accepted on a plaintext channel", mode)
		}
		if !strings.Contains(err.Error(), "TRON_API_KEY") ||
			!strings.Contains(err.Error(), "cleartext") {
			t.Fatalf("%s: refusal does not name the credential: %v", mode, err)
		}
		if err := tronTransportGate(
			mode, "grpc.trongrid.io:50051", true, "secret-key",
		); err != nil {
			t.Fatalf("%s: a TLS channel with a key was refused: %v", mode, err)
		}
	}
}

func TestTronTransportGateRequiresTLSForPublicMainnetGRPC(t *testing.T) {
	// The shipped defaults: TronGrid's public endpoint with TLS off.
	err := tronTransportGate(config.ModeMainnet, "grpc.trongrid.io:50051", false, "")
	if err == nil {
		t.Fatal("mainnet accepted plaintext gRPC to a public endpoint")
	}
	if !strings.Contains(err.Error(), "TRON_NODE_TLS=true") ||
		!strings.Contains(err.Error(), "grpc.trongrid.io:50051") {
		t.Fatalf("refusal names neither the fix nor the endpoint: %v", err)
	}

	if err := tronTransportGate(
		config.ModeMainnet, "grpc.trongrid.io:50051", true, "",
	); err != nil {
		t.Fatalf("mainnet over TLS was refused: %v", err)
	}
	if err := tronTransportGate(
		config.ModeTestnet, "grpc.nile.trongrid.io:50051", false, "",
	); err != nil {
		t.Fatalf("testnet plaintext was refused: %v", err)
	}
	for _, local := range []string{
		"127.0.0.1:50051", "localhost:50051", "10.0.3.9:50051",
		"192.168.1.20:50051", "[::1]:50051",
	} {
		if err := tronTransportGate(config.ModeMainnet, local, false, ""); err != nil {
			t.Fatalf("a local mainnet node at %s was refused: %v", local, err)
		}
	}
	for _, remote := range []string{
		"tron-node.internal:50051", "203.0.113.7:50051", "grpc.example.test:50051",
	} {
		if err := tronTransportGate(
			config.ModeMainnet, remote, false, "",
		); err == nil {
			t.Fatalf("a mainnet plaintext endpoint at %s was accepted", remote)
		}
	}
}

func TestMainnetTronConfirmationsNeedAnOperatorApproval(t *testing.T) {
	err := requireApprovedTronConfirmations(config.ModeMainnet, 25, "")
	if err == nil {
		t.Fatal("mainnet seeded an unapproved confirmation policy")
	}
	if !strings.Contains(err.Error(), "TRON_CANONICAL_CONFIRMATIONS_APPROVED=25") {
		t.Fatalf("refusal does not restate the depth to approve: %v", err)
	}

	if err := requireApprovedTronConfirmations(
		config.ModeMainnet, 25, "19",
	); err == nil {
		t.Fatal("a stale approval was accepted against a different depth")
	}

	if err := requireApprovedTronConfirmations(
		config.ModeMainnet, 12, "12",
	); err == nil {
		t.Fatal("mainnet accepted a depth below solidification")
	}

	for _, depth := range []int64{tronSolidifiedConfirmations, 25} {
		if err := requireApprovedTronConfirmations(
			config.ModeMainnet, depth, strconv.FormatInt(depth, 10),
		); err != nil {
			t.Fatalf("an approved mainnet depth of %d was refused: %v", depth, err)
		}
	}
	if err := requireApprovedTronConfirmations(config.ModeTestnet, 25, ""); err != nil {
		t.Fatalf("testnet demanded an approval: %v", err)
	}
}

// A depth is read as written: a base-0 parser seeds 031 as 25 and names 025 as 21.
func TestTronConfirmationDepthsAreReadAsPlainDecimals(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		mode     config.Mode
		settings map[string]string
		// Empty composes at the default 25.
		refused string
	}{
		{"mainnet depth with a leading zero", config.ModeMainnet, map[string]string{
			"TRON_CANONICAL_CONFIRMATIONS": "031", "TRON_CANONICAL_CONFIRMATIONS_APPROVED": "031",
		}, `TRON_CANONICAL_CONFIRMATIONS="031" is not a plain decimal number`},
		{"mainnet approval with a leading zero", config.ModeMainnet, map[string]string{
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED": "025",
		}, `TRON_CANONICAL_CONFIRMATIONS_APPROVED="025" is not a plain decimal number`},
		{"testnet depth in hex", config.ModeTestnet, map[string]string{
			"TRON_CANONICAL_CONFIRMATIONS": "0x19",
		}, `TRON_CANONICAL_CONFIRMATIONS="0x19" is not a plain decimal number`},
		// Testnet never reads the approval.
		{"testnet approval in hex", config.ModeTestnet, map[string]string{
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED": "0x19",
		}, ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			reference, network := tronruntime.NileReference, constants.GetTronBlockchainID(models.TronTestnetNile)
			if scenario.mode == config.ModeMainnet {
				reference, network = tronruntime.MainnetReference, constants.GetTronBlockchainID(models.TronMainnet)
			}
			chain := loadTronChain(t, db, startTronNode(t, reference, false), scenario.settings, scenario.mode)
			t.Cleanup(func() { _ = chain.Close() })
			if scenario.mode == config.ModeMainnet {
				seedSignerBinding(t, db, network, chain)
			}
			err := chain.Provision(context.Background())
			depth, seeded := storedConfirmationDepth(t, db, network)
			if scenario.refused == "" {
				if err != nil || depth != 25 {
					t.Fatalf("Provision = %v with policy %d (seeded %v), want Tron composed at 25", err, depth, seeded)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), scenario.refused) {
				t.Fatalf("Provision = %v, want a refusal saying %q", err, scenario.refused)
			}
			if seeded {
				t.Fatalf("refused, yet the policy was seeded at %d", depth)
			}
		})
	}
}
