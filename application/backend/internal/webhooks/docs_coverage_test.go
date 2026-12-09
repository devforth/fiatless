//go:build docscoverage

package webhooks_test

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Check 2. Run the whole suite with FIATLESS_WEBHOOK_OBSERVED set to a directory first; each gap is a
// documented event or data property that no test emitted: a missing test or a dead event.
func TestEveryDocumentedWebhookWasEmitted(t *testing.T) {
	dir := strings.TrimSpace(os.Getenv(testutil.WebhookObservedEnv))
	if dir == "" {
		t.Fatalf("set %s to the directory the suite recorded into", testutil.WebhookObservedEnv)
	}
	files, err := filepath.Glob(filepath.Join(dir, "observed-*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s holds no observations (err %v); run the suite with it set first", dir, err)
	}
	observed := map[string]bool{}
	for _, name := range files {
		file, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			observed[scanner.Text()] = true
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		_ = file.Close()
	}
	gaps, err := webhookCoverageGaps(loadCatalog(t), observed)
	if err != nil {
		t.Fatal(err)
	}
	for _, gap := range gaps {
		t.Error(gap)
	}
}
