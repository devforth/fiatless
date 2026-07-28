package chains

import (
	"strings"
	"testing"

	"fiatless/internal/config"
)

// These cover the two mainnet Tron refusals from the 2026-07-28 re-audit
// (section 7, security/custody): the public gRPC default is plaintext, and the
// provider API key rides that same channel as metadata.
//
// Both gates are pure functions on purpose. They run inside Init and Provision,
// before any dial and before any provisioning write, so a test that had to boot
// a chain to reach them would be testing the wiring instead of the rule.

func TestTronTransportGateRefusesTheKeyOnAnInsecureChannel(t *testing.T) {
	// Every mode, not just mainnet. NewTronClient attaches TRON-PRO-API-KEY to
	// every unary call, and an insecure gRPC channel is HTTP/2 cleartext — the
	// key is on the wire wherever the process runs.
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		err := tronTransportGate(mode, "127.0.0.1:50051", false, "secret-key")
		if err == nil {
			t.Fatalf("%s: the API key was accepted on a plaintext channel", mode)
		}
		if !strings.Contains(err.Error(), "TRON_API_KEY") ||
			!strings.Contains(err.Error(), "cleartext") {
			t.Fatalf("%s: refusal does not name the credential: %v", mode, err)
		}
		// And the same key over TLS is fine — the gate is about the channel, not
		// about having a key at all.
		if err := tronTransportGate(
			mode, "grpc.trongrid.io:50051", true, "secret-key",
		); err != nil {
			t.Fatalf("%s: a TLS channel with a key was refused: %v", mode, err)
		}
	}
}

func TestTronTransportGateRequiresTLSForPublicMainnetGRPC(t *testing.T) {
	// The shipped default: no TRON_NODE_ADDRESS resolves to TronGrid's public
	// mainnet endpoint, and TRON_NODE_TLS defaults to false.
	err := tronTransportGate(config.ModeMainnet, "grpc.trongrid.io:50051", false, "")
	if err == nil {
		t.Fatal("mainnet accepted plaintext gRPC to a public endpoint")
	}
	if !strings.Contains(err.Error(), "TRON_NODE_TLS=true") ||
		!strings.Contains(err.Error(), "grpc.trongrid.io:50051") {
		t.Fatalf("refusal names neither the fix nor the endpoint: %v", err)
	}

	// Not stuck shut, in three directions: TLS on, off-mainnet, and a node on
	// this host or a private network.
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
	// An unresolvable or bare hostname is PUBLIC. Guessing the other way would
	// silently exempt every misspelled endpoint from the rule.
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

// TestMainnetTronConfirmationsNeedAnOperatorApproval pins the second half of
// U5's policy item. TRON_CANONICAL_CONFIRMATIONS carries `default=25` and
// provisioning writes it into an IMMUTABLE policy revision, so a deployment that
// never mentioned Tron would silently fix mainnet finality at a number chosen by
// a struct tag.
func TestMainnetTronConfirmationsNeedAnOperatorApproval(t *testing.T) {
	// Unapproved: the shipped default is refused, and the refusal states the
	// exact value the operator has to restate.
	err := requireApprovedTronConfirmations(config.ModeMainnet, 25, 0)
	if err == nil {
		t.Fatal("mainnet seeded an unapproved confirmation policy")
	}
	if !strings.Contains(err.Error(), "TRON_CANONICAL_CONFIRMATIONS_APPROVED=25") {
		t.Fatalf("refusal does not restate the depth to approve: %v", err)
	}

	// An approval that does not match is not an approval: it was given against a
	// depth somebody has since changed.
	if err := requireApprovedTronConfirmations(
		config.ModeMainnet, 25, 19,
	); err == nil {
		t.Fatal("a stale approval was accepted against a different depth")
	}

	// Below Tron's own solidification depth, matching or not.
	if err := requireApprovedTronConfirmations(
		config.ModeMainnet, 12, 12,
	); err == nil {
		t.Fatal("mainnet accepted a depth below solidification")
	}

	// The approved cases, including exactly the depth the back office renders.
	for _, depth := range []int64{tronSolidifiedConfirmations, 25} {
		if err := requireApprovedTronConfirmations(
			config.ModeMainnet, depth, depth,
		); err != nil {
			t.Fatalf("an approved mainnet depth of %d was refused: %v", depth, err)
		}
	}
	// Testnet is unaffected: a wrong depth there costs a re-provision.
	if err := requireApprovedTronConfirmations(config.ModeTestnet, 25, 0); err != nil {
		t.Fatalf("testnet demanded an approval: %v", err)
	}
}
