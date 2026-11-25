package evmsweep

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type secretBearingSigner struct{ secret string }

func (s secretBearingSigner) Address() string { return "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t" }

func TestAResolvedChainSignerNeverPrintsItsKey(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-private-key-bytes"
	resolved, err := newResolvedSigner(
		TronProfile, secretBearingSigner{secret: secret}, "local://test/tron", "v1",
	)
	if err != nil {
		t.Fatalf("resolve a valid signer: %v", err)
	}
	encoded, err := json.Marshal(resolved)
	if err != nil {
		t.Fatal(err)
	}
	for name, rendered := range map[string]string{
		"%v":   fmt.Sprintf("%v", resolved),
		"%+v":  fmt.Sprintf("%+v", resolved),
		"%#v":  fmt.Sprintf("%#v", resolved),
		"json": string(encoded),
	} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("%s rendered the wrapped signer's secret: %s", name, rendered)
		}
		if !strings.Contains(rendered, "redacted") {
			t.Fatalf("%s did not render the redaction marker: %s", name, rendered)
		}
	}
	if resolved.Address() != "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t" ||
		resolved.signerFor().secret != secret {
		t.Fatal("redaction changed what the wrapper hands the builder")
	}
	if _, err := newResolvedSigner(
		SolanaProfile, secretBearingSigner{secret: secret}, "local://test/tron", "v1",
	); err == nil {
		t.Fatal("a Tron address was accepted as a Solana signer")
	}
}
