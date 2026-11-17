package repositories

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The console says why a refunded payout waits; a code it does not know reads there as an error with its raw code.
func TestTheConsoleSaysWhyEveryRefundedPayoutWaits(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "custom", "withdrawalState.ts"))
	if err != nil {
		t.Fatalf("read the console's payout states: %v", err)
	}
	block := regexp.MustCompile(`(?s)\nconst WAITING: Record<string, \{ reason: string; why: string \}> = \{\n(.*?)\n\};`).
		FindSubmatch(source)
	if block == nil {
		t.Fatal("custom/withdrawalState.ts no longer lists WAITING as a literal")
	}
	for _, code := range networkBackPressureCodes {
		if !regexp.MustCompile(`(?m)^  ` + code + `: `).Match(block[1]) {
			t.Errorf("the console has no waiting line for %s, which the merchant API reads as network_unavailable", code)
		}
	}
}
