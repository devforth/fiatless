//go:build docscoverage

package webhooks_test

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

// The paths testutil records for emitted data: object keys, "[]" for array items.
func documentedDataPaths(catalog testutil.OpenAPIDocument, schema map[string]any, prefix string) []string {
	var paths []string
	properties, _ := schema["properties"].(map[string]any)
	for name, raw := range properties {
		property, _ := catalog.Resolve(raw.(map[string]any))
		paths = append(paths, prefix+name)
		if items, ok := property["items"].(map[string]any); ok {
			item, _ := catalog.Resolve(items)
			paths = append(paths, documentedDataPaths(catalog, item, prefix+name+"[].")...)
		}
		if property["properties"] != nil {
			paths = append(paths, documentedDataPaths(catalog, property, prefix+name+".")...)
		}
	}
	sort.Strings(paths)
	return paths
}

// Check 2: a documented event type, or a family's data property, that no test emitted.
func webhookCoverageGaps(catalog testutil.OpenAPIDocument, observed map[string]bool) ([]string, error) {
	var gaps []string
	emittedPaths := map[string]map[string]bool{}
	for line := range observed {
		eventType, path, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		if emittedPaths[family(eventType)] == nil {
			emittedPaths[family(eventType)] = map[string]bool{}
		}
		emittedPaths[family(eventType)][path] = true
	}
	checked := map[string]bool{}
	for _, eventType := range catalogEventTypes(catalog) {
		if !observed[eventType] {
			gaps = append(gaps, fmt.Sprintf("no test emitted %s", eventType))
		}
		ref, schema, err := eventDataSchema(catalog, eventType)
		if err != nil {
			return nil, err
		}
		if checked[ref] {
			continue
		}
		checked[ref] = true
		for _, path := range documentedDataPaths(catalog, schema, "") {
			if !emittedPaths[family(eventType)][path] {
				gaps = append(gaps, fmt.Sprintf("no test emitted %s.* data property %s", family(eventType), path))
			}
		}
	}
	sort.Strings(gaps)
	return gaps, nil
}
