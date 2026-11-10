package main

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// Production mode is mainnet: there a missing key would leave merchants unannounced for as long as it runs.
func TestAMainnetProcessWithoutAWebhookSigningKeyRefusesToStart(t *testing.T) {
	output, err := runFiatless(t, []string{
		"MODE=mainnet", "API_AUTH_KEYS_JSON=" + apiKeys(),
		"DATABASE_DSN=host=db.fixture.invalid user=fiatless_runtime dbname=fiatless sslmode=verify-full",
	}, "")
	if err == nil || !strings.Contains(output, "WEBHOOK_SIGNING_KEY is required on mainnet") {
		t.Fatalf("mainnet without a webhook key: exit %v, want a refusal naming the key:\n%s", err, output)
	}
}

func TestATestnetProcessSaysAtStartupWhetherItDeliversWebhooks(t *testing.T) {
	dsn := runtimeDSN(t, testutil.NewPostgresDB(t))
	const off = "webhook delivery is off: WEBHOOK_SIGNING_KEY is empty"
	for name, run := range map[string]struct {
		env  []string
		want bool
	}{
		"without a key": {nil, true},
		"with a key":    {[]string{"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43)}, false},
	} {
		output, err := runFiatless(t, append([]string{dsn, "MODE=testnet", "PORT=0", "API_AUTH_KEYS_JSON=" + apiKeys()},
			run.env...), "server started")
		if err != nil || !strings.Contains(output, "server started") {
			t.Fatalf("%s: the testnet process did not start (%v):\n%s", name, err, output)
		}
		if strings.Contains(output, off) != run.want {
			t.Fatalf("%s: startup says webhooks are off = %t, want %t:\n%s", name, !run.want, run.want, output)
		}
		if run.want && !strings.Contains(output, "the api is recreated with the new environment") {
			t.Fatalf("%s: the warning does not say the api must be recreated:\n%s", name, output)
		}
	}
}
