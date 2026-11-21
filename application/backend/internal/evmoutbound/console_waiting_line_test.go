package evmoutbound

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// A nonce drift writes its code on every queued payout of the network; the console says why they wait, not an error.
func TestTheConsoleSaysWhyAPayoutWaitsOnTheTreasurysNonce(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "custom", "withdrawalState.ts"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)\nconst WAITING: Record<string, \{ reason: string; why: string \}> = \{\n(.*?)\n\};`).
		FindSubmatch(source)
	if block == nil || !regexp.MustCompile(`(?m)^  `+treasuryNonceDriftCode+`: `).Match(block[1]) {
		t.Errorf("the console has no waiting line for %s", treasuryNonceDriftCode)
	}
}
