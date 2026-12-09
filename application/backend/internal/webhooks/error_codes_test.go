package webhooks_test

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// last_error_code is a closed enum in the spec: every code the worker and the store write is one of it, and each is
// written somewhere.
func TestEveryDeliveryErrorCodeWrittenIsTheSpecsEnum(t *testing.T) {
	var written []string
	for file, pattern := range map[string]*regexp.Regexp{
		"worker.go": regexp.MustCompile(`Mark(?:Attempt|Permanently)Failed\(ctx, claim, [^,]+, "([a-z_]+)"\)`),
		"store.go":  regexp.MustCompile(`last_error_code = '([a-z_]+)'`),
	} {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range pattern.FindAllStringSubmatch(string(source), -1) {
			written = append(written, match[1])
		}
	}
	slices.Sort(written)
	written = slices.Compact(written)
	spec, err := testutil.LoadOpenAPIDocument("api/fiatless-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schemas, _ := spec.Root["components"].(map[string]any)["schemas"].(map[string]any)
	codes, _ := schemas["WebhookDeliveryErrorCode"].(map[string]any)
	enum, _ := codes["enum"].([]any)
	var documented []string
	for _, value := range enum {
		documented = append(documented, value.(string))
	}
	slices.Sort(documented)
	if len(written) < 6 || !slices.Equal(written, documented) {
		t.Fatalf("the worker and the store write %v, the spec's WebhookDeliveryErrorCode lists %v", written, documented)
	}
}
