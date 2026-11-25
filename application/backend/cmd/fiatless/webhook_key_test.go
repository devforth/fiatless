package main

import (
	"strings"
	"testing"
)

// No network runs without the key, the api nor any command: merchants would hear of nothing for as long as it ran.
func TestNothingStartsWithoutAWebhookSigningKeyOnAnyNetwork(t *testing.T) {
	for _, mode := range []string{"testnet", "mainnet"} {
		for _, args := range [][]string{nil, {"recovery-status"}} {
			output, err := runFiatless(t, []string{
				"MODE=" + mode, "PORT=0", "API_AUTH_KEYS_JSON=" + apiKeys(), "WEBHOOK_SIGNING_KEY=",
				"DATABASE_DSN=host=db.fixture.invalid user=fiatless_runtime dbname=fiatless sslmode=verify-full",
			}, "server started", args...)
			if err == nil || !strings.Contains(output, "WEBHOOK_SIGNING_KEY is required") {
				t.Fatalf("%s %v without a webhook key: exit %v, want a refusal naming the key:\n%s", mode, args, err,
					output)
			}
		}
	}
}
