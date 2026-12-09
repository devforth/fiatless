package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/builtins"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	bitcoinwallets "github.com/devforth/fiatless/application/backend/internal/wallets/bitcoin"
	btcaddress "github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/address"
	bipwallet "github.com/devforth/fiatless/application/backend/pkg/wallet"
)

// Pages whose run blocks execute, relative to this package; the site's pages join the fixture here.
var docsExamplePages = []string{docsExampleFixture, "../../../frontend/docs-site/quickstart.md"}

const (
	docsExampleFixture = "testdata/docs_example_fixture.md"
	docsExampleKey     = "fiatless-docs-example-key"
	// Pages show this URL in the endpoint a block registers.
	docsWebhookURL = "https://example.com/fiatless/events"
	// BIP-39's public test mnemonic: pages show the addresses it derives.
	docsMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
)

func TestDocsExamples(t *testing.T) {
	spec := loadDocsSpec(t)

	for _, page := range docsExamplePages {
		t.Run(page, func(t *testing.T) {
			markdown, err := os.ReadFile(page)
			if err != nil {
				t.Fatal(err)
			}
			if err := runDocsPage(t, spec, page, string(markdown)); err != nil {
				t.Fatal(err)
			}
		})
	}

	raw, err := os.ReadFile(docsExampleFixture)
	if err != nil {
		t.Fatal(err)
	}
	fixture := string(raw)
	networks := `curl -sS "$FIATLESS_URL/api/v1/networks" \`
	for _, tc := range []struct {
		name, old, new string
		breakSpec      func(docsSpec)
		want           string
	}{
		{name: "a wrong status", old: "<!-- run: getWallet 200 -->", new: "<!-- run: getWallet 404 -->",
			want: "getWallet 404: the server answered 200, the marker says 404"},
		{name: "a wrong field", old: `"held": "0"`, new: `"held": "1"`,
			want: `listBalances 200: the page's JSON differs from the response:` + "\n" + `$.data[0].held: the page shows "1", the server sent "0"`},
		{name: "a renamed field", old: `"logo_url": "/static/btc.svg"`, new: `"logo": "/static/btc.svg"`,
			want: "$.data[0].logo: the page shows a field the server did not send\n$.data[0].logo_url: the server sent a field the page does not show"},
		{name: "an undocumented status", old: "<!-- run: listNetworks 200", new: "<!-- run: listNetworks 201",
			want: "listNetworks 201: listNetworks documents no 201 response"},
		{name: "a block calling another operation", old: "<!-- run: listNetworks 200", new: "<!-- run: listWallets 200",
			want: "listWallets 200: the block called GET /api/v1/networks, which is not listWallets"},
		{name: "a block making two requests", old: networks, new: "curl -sS -o /dev/null \"$FIATLESS_URL/api/v1/networks\"\n" + networks,
			want: "listNetworks 200: the block made 2 requests, want exactly one"},
		{name: "a failing block", old: networks, new: "false\n" + networks,
			want: "listNetworks 200: the block failed: exit status 1"},
		{name: "a response that is not JSON", old: networks, new: `curl -sS -o /dev/null -w 'not json' "$FIATLESS_URL/api/v1/networks" \`,
			want: "listNetworks 200: the response is not JSON"},
		{name: "a capture the response lacks", old: "NETWORK_ID=data.0.id", new: "NETWORK_ID=data.0.network_id",
			want: "listNetworks 200: NETWORK_ID=data.0.network_id: the response has no data.0.network_id"},
		{name: "a response that breaks the spec", breakSpec: func(s docsSpec) {
			addressType := s.doc.Root["components"].(map[string]any)["schemas"].(map[string]any)["AddressType"]
			addressType.(map[string]any)["enum"] = []any{"bech32"}
		}, want: `listNetworks 200: the response breaks the spec:` + "\n" + `$.data[0].address_type: enum: "p2tr" is not one of ["bech32"]`},
		{name: "a status documented without a JSON body", breakSpec: func(s docsSpec) {
			s.operations["listNetworks"].responses["200"] = map[string]any{"description": "no body"}
		}, want: "listNetworks 200: listNetworks documents no JSON body for 200"},
		{name: "an unknown operation", old: "<!-- run: getWallet 200", new: "<!-- run: getWalet 200",
			want: "getWalet 200: the spec has no operation getWalet"},
		{name: "a malformed marker", old: "<!-- run: getWallet 200 -->", new: "<!-- run: getWallet -->",
			want: "want <!-- run: <operationId> <status> [NAME=path ...] -->"},
		{name: "a status that is no number", old: "<!-- run: getWallet 200", new: "<!-- run: getWallet OK",
			want: `status "OK" is not a number`},
		{name: "a capture that is not NAME=path", old: "WALLET_ID=id", new: "wallet_id=id",
			want: `createWallet 201: capture "wallet_id=id" is not NAME=path`},
		{name: "a marker without its blocks", old: "<!-- run: getPayout 200 -->",
			new:  "<!-- run: getPayout 200 -->\n<!-- run: getPayout 200 -->",
			want: "getPayout 200: the marker has no sh block and json response"},
		{name: "a marker the parser skips", old: "<!-- run: getPayout 200 -->", new: "Read it back. <!-- run: getPayout 200 -->",
			want: "docs_example_fixture.md: 8 run markers, but 7 stand on their own line outside a code block"},
		{name: "a block in another language", old: "```sh\n" + networks, new: "```bash\n" + networks,
			want: `listNetworks 200: the marker takes a sh block, then its json response; found a "bash" block`},
		{name: "a response block that is not JSON", old: `"spendable": true`, new: `"spendable": true,`,
			want: "listBalances 200: the json block is not JSON"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			page, pageSpec := fixture, spec
			if tc.breakSpec != nil {
				pageSpec = loadDocsSpec(t)
				tc.breakSpec(pageSpec)
			} else if count := strings.Count(fixture, tc.old); count != 1 {
				t.Fatalf("the fixture holds %q %d times, want once", tc.old, count)
			} else {
				page = strings.Replace(fixture, tc.old, tc.new, 1)
			}
			err := runDocsPage(t, pageSpec, docsExampleFixture, page)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v\nwant one containing %q", err, tc.want)
			}
		})
	}
	t.Run("refuses a page without run blocks", func(t *testing.T) {
		err := runDocsPage(t, spec, "empty.md", "# Quickstart\n\n```sh\ncurl -sS \"$FIATLESS_URL\"\n```\n")
		if err == nil || !strings.Contains(err.Error(), "empty.md has no run blocks") {
			t.Fatalf("error = %v, want the page named as having no run blocks", err)
		}
	})

	var examples []docsSpecExample
	for _, file := range docsSpecFiles {
		doc, err := testutil.LoadOpenAPIDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		found, problems := collectDocsSpecExamples(file, doc)
		for _, problem := range problems {
			t.Error(problem)
		}
		if len(found) == 0 {
			t.Errorf("%s: read no example; the walk misses them", file)
		}
		examples = append(examples, found...)
	}
	t.Run("every answer of every operation has an example its schema takes", func(t *testing.T) {
		for _, problem := range docsSchemaProblems(examples) {
			t.Error(problem)
		}
	})
	t.Run("the examples tell one story", func(t *testing.T) {
		for _, problem := range docsStoryProblems(examples) {
			t.Error(problem)
		}
	})
	listNetworksMedia := func(t *testing.T) (testutil.OpenAPIDocument, map[string]any) {
		doc := loadDocsSpec(t).doc
		media := doc.Root["paths"].(map[string]any)["/networks"].(map[string]any)["get"].(map[string]any)["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
		return doc, media
	}
	t.Run("refuses an answer without an example", func(t *testing.T) {
		doc, media := listNetworksMedia(t)
		delete(media, "example")
		_, problems := collectDocsSpecExamples("fiatless-v1.yaml", doc)
		if want := []string{"fiatless-v1.yaml listNetworks 200 application/json: no example"}; !reflect.DeepEqual(problems, want) {
			t.Fatalf("problems = %q, want %q", problems, want)
		}
	})
	t.Run("refuses an example its schema does not take", func(t *testing.T) {
		doc, media := listNetworksMedia(t)
		media["example"].(map[string]any)["data"].([]any)[0].(map[string]any)["address_type"] = "base64"
		found, _ := collectDocsSpecExamples("fiatless-v1.yaml", doc)
		problems := docsSchemaProblems(found)
		want := `fiatless-v1.yaml listNetworks 200 application/json: $.data[0].address_type: enum: "base64" is not one of`
		if len(problems) != 1 || !strings.HasPrefix(problems[0], want) {
			t.Fatalf("problems = %q, want one starting %q", problems, want)
		}
	})
	for _, tc := range []struct {
		name  string
		said  []any
		wants string
	}{
		{"a network id two codes name", []any{
			map[string]any{"network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3", "network": "bitcoin"},
			map[string]any{"data": map[string]any{"network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3", "network": "tron"}},
		}, `network 3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3: its code is "bitcoin" in example 0, "tron" in example 1`},
		{"a payout of two networks", []any{
			map[string]any{"id": "c17401b0-2256-438c-b9fd-4b860c9216a7", "destination": map[string]any{}, "external_id": "p",
				"network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3"},
			map[string]any{"payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7", "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce"},
		}, `payout c17401b0-2256-438c-b9fd-4b860c9216a7: its network is "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3" in example 0, "6e0b6d56-aada-4742-9834-e30fa25e13ce" in example 1`},
		{"a customer address two customers own", []any{
			map[string]any{"credits": []any{map[string]any{"wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a", "external_id": "8842"}}},
			map[string]any{"id": "1080986a-b3b8-458c-a9cb-855f77f0189a", "address": "a", "assets": []any{}, "external_id": "8843"},
		}, `wallet 1080986a-b3b8-458c-a9cb-855f77f0189a: its external_id is "8842" in example 0, "8843" in example 1`},
		{"an id naming two kinds", []any{
			map[string]any{"wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a"},
			map[string]any{"payout_id": "1080986a-b3b8-458c-a9cb-855f77f0189a"},
		}, `1080986a-b3b8-458c-a9cb-855f77f0189a names a wallet in example 0 and a payout in example 1`},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			examples := make([]docsSpecExample, len(tc.said))
			for i, value := range tc.said {
				examples[i] = docsSpecExample{where: fmt.Sprintf("example %d", i), value: value}
			}
			if problems := docsStoryProblems(examples); !reflect.DeepEqual(problems, []string{tc.wants}) {
				t.Fatalf("problems = %q, want %q", problems, tc.wants)
			}
		})
	}
}

// Every 2xx answer of both REST specs' operations, and every event the webhook catalog sends, has an example.
var docsSpecFiles = []string{"api/fiatless-v1.yaml", "api/fiatless-operator.yaml", "api/fiatless-v1-webhooks.yaml"}

type docsSpecExample struct {
	where  string
	value  any
	schema map[string]any
	doc    testutil.OpenAPIDocument
}

// Each answer's example, or each of its named examples' values; an answer with neither is a problem.
func collectDocsSpecExamples(file string, doc testutil.OpenAPIDocument) ([]docsSpecExample, []string) {
	var (
		examples []docsSpecExample
		problems []string
	)
	name := file[strings.LastIndex(file, "/")+1:]
	take := func(where string, media map[string]any) {
		schema, _ := media["schema"].(map[string]any)
		if value, ok := media["example"]; ok {
			examples = append(examples, docsSpecExample{where: where, value: value, schema: schema, doc: doc})
			return
		}
		named, _ := media["examples"].(map[string]any)
		if len(named) == 0 {
			problems = append(problems, where+": no example")
		}
		for _, key := range slices.Sorted(maps.Keys(named)) {
			entry, _ := named[key].(map[string]any)
			examples = append(examples, docsSpecExample{where: where + " " + key, value: entry["value"], schema: schema, doc: doc})
		}
	}
	paths, _ := doc.Root["paths"].(map[string]any)
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item, _ := paths[path].(map[string]any)
		for _, method := range slices.Sorted(maps.Keys(item)) {
			operation, _ := item[method].(map[string]any)
			id, _ := operation["operationId"].(string)
			responses, _ := operation["responses"].(map[string]any)
			for _, status := range slices.Sorted(maps.Keys(responses)) {
				response, _ := responses[status].(map[string]any)
				if response, _ = doc.Resolve(response); id == "" || !strings.HasPrefix(status, "2") || response == nil {
					continue
				}
				content, _ := response["content"].(map[string]any)
				for _, mediaType := range slices.Sorted(maps.Keys(content)) {
					media, _ := content[mediaType].(map[string]any)
					take(fmt.Sprintf("%s %s %s %s", name, id, status, mediaType), media)
				}
			}
		}
	}
	webhooks, _ := doc.Root["webhooks"].(map[string]any)
	for _, event := range slices.Sorted(maps.Keys(webhooks)) {
		post, _ := webhooks[event].(map[string]any)["post"].(map[string]any)
		body, _ := post["requestBody"].(map[string]any)
		body, _ = doc.Resolve(body)
		content, _ := body["content"].(map[string]any)
		media, _ := content["application/json"].(map[string]any)
		take(name+" "+event, media)
	}
	return examples, problems
}

// Each example against the schema of the answer or event it shows.
func docsSchemaProblems(examples []docsSpecExample) []string {
	var problems []string
	for _, example := range examples {
		for _, problem := range example.doc.Validate(example.value, example.schema, "$") {
			problems = append(problems, example.where+": "+problem)
		}
	}
	return problems
}

// One story: wherever an example names an id, it names one network, asset, customer address, payout, transaction or
// endpoint, with the same code, network and external_id everywhere.
func docsStoryProblems(examples []docsSpecExample) []string {
	type said struct{ value, where string }
	var (
		problems []string
		facts    = map[[3]string]said{}
		kinds    = map[string]said{}
	)
	var walk func(node any, where string)
	walk = func(node any, where string) {
		switch typed := node.(type) {
		case []any:
			for _, item := range typed {
				walk(item, where)
			}
		case map[string]any:
			ids := docsObjectIDs(typed)
			for _, kind := range slices.Sorted(maps.Keys(ids)) {
				id := ids[kind]
				if first, ok := kinds[id]; !ok {
					kinds[id] = said{kind, where}
				} else if first.value != kind {
					problems = append(problems, fmt.Sprintf("%s names a %s in %s and a %s in %s", id, first.value,
						first.where, kind, where))
				}
			}
			for _, fact := range docsObjectFacts(typed) {
				key := [3]string{fact[0], fact[1], fact[2]}
				if first, ok := facts[key]; !ok {
					facts[key] = said{fact[3], where}
				} else if first.value != fact[3] {
					problems = append(problems, fmt.Sprintf("%s %s: its %s is %q in %s, %q in %s", fact[0], fact[1],
						fact[2], first.value, first.where, fact[3], where))
				}
			}
			for _, key := range slices.Sorted(maps.Keys(typed)) {
				walk(typed[key], where)
			}
		}
	}
	for _, example := range examples {
		walk(example.value, example.where)
	}
	return problems
}

// The ids an object names, by kind: each <kind>_id, and its own id when its shape says what it is.
func docsObjectIDs(object map[string]any) map[string]string {
	has := func(keys ...string) bool {
		for _, key := range keys {
			if _, ok := object[key]; !ok {
				return false
			}
		}
		return true
	}
	ids := map[string]string{}
	for _, kind := range []string{"network", "asset", "wallet", "payout", "transaction", "endpoint"} {
		if id, _ := object[kind+"_id"].(string); id != "" {
			ids[kind] = id
		}
	}
	own := ""
	switch {
	case has("family", "code"):
		own = "network"
	case has("standard", "decimals"):
		own = "asset"
	case has("address", "assets", "external_id"):
		own = "wallet"
	case has("destination", "external_id"):
		own = "payout"
	case has("tx_hash", "amounts"):
		own = "transaction"
	case has("url", "events"):
		own = "endpoint"
	}
	if id, _ := object["id"].(string); own != "" && id != "" {
		ids[own] = id
	}
	return ids
}

// What an object says of the ids it names: {kind, id, attribute, value}.
func docsObjectFacts(object map[string]any) [][4]string {
	ids := docsObjectIDs(object)
	text := func(key string) string {
		value, _ := object[key].(string)
		return value
	}
	var facts [][4]string
	say := func(kind, attribute, value string) {
		if id, ok := ids[kind]; ok && value != "" {
			facts = append(facts, [4]string{kind, id, attribute, value})
		}
	}
	if _, ok := object["family"]; ok {
		say("network", "code", text("code"))
	}
	say("network", "code", text("network"))
	if _, ok := object["standard"]; ok {
		say("asset", "code", text("code"))
	}
	say("asset", "code", text("asset"))
	for _, kind := range []string{"asset", "wallet", "payout", "transaction"} {
		say(kind, "network", text("network_id"))
	}
	// A payout's external_id is its own; elsewhere it names the customer the address belongs to.
	if _, ok := ids["payout"]; ok {
		say("payout", "external_id", text("external_id"))
	} else {
		say("wallet", "external_id", text("external_id"))
	}
	return facts
}

func TestDocsExampleComparison(t *testing.T) {
	sent := map[string]any{
		"id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f", "created_at": "2026-09-24T12:34:56.123456Z",
		"secret": "whsec_" + strings.Repeat("ab", 21) + "a=", "amount": "0.5", "tag": nil, "items": []any{1.0},
	}
	shown := func(key string, value any) map[string]any {
		page := map[string]any{}
		for name, sentValue := range sent {
			page[name] = sentValue
		}
		page["id"], page["created_at"], page["secret"] = "9d1c1c0e-2b7a-4b1e-8f3a-5a6b7c8d9e0f", "2026-09-24T10:00:00Z", "whsec_…"
		if value == nil {
			delete(page, key)
		} else if key != "" {
			page[key] = value
		}
		return page
	}
	for name, tc := range map[string]struct {
		page any
		want []string
	}{
		"ids, times and secrets by format": {shown("", nil), nil},
		"a different value":                {shown("amount", "0.6"), []string{`$.amount: the page shows "0.6", the server sent "0.5"`}},
		"an id that is no id":              {shown("id", "…"), []string{`$.id: the page shows "…", the server sent "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"`}},
		"a time where an id is":            {shown("id", "2026-09-24T10:00:00Z"), []string{`$.id: the page shows a time, the server sent "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"`}},
		"a missing field":                  {shown("tag", nil), []string{`$.tag: the server sent a field the page does not show`}},
		"an extra field":                   {shown("note", "x"), []string{`$.note: the page shows a field the server did not send`}},
		"a different type":                 {shown("items", []any{"1"}), []string{`$.items[0]: the page shows "1", the server sent 1`}},
		"a different length":               {shown("items", []any{}), []string{`$.items: the page shows 0 items, the server sent [1]`}},
	} {
		var problems []string
		compareDocsExample(tc.page, sent, "$", &problems)
		if !reflect.DeepEqual(problems, tc.want) {
			t.Errorf("%s: problems = %q, want %q", name, problems, tc.want)
		}
	}
	var problems []string
	compareDocsExample("whsec_…", "whsec_not-hex", "$.secret", &problems)
	if want := []string{`$.secret: the page shows a secret, the server sent "whsec_not-hex"`}; !reflect.DeepEqual(problems, want) {
		t.Errorf("a malformed secret: problems = %q, want %q", problems, want)
	}
}

type docsSpec struct {
	doc        testutil.OpenAPIDocument
	operations map[string]docsOperation
}

type docsOperation struct {
	method    string
	path      *regexp.Regexp
	responses map[string]any
}

func loadDocsSpec(t *testing.T) docsSpec {
	t.Helper()
	doc, err := testutil.LoadOpenAPIDocument("api/fiatless-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	prefix := ""
	if servers, ok := doc.Root["servers"].([]any); ok && len(servers) > 0 {
		if server, ok := servers[0].(map[string]any); ok {
			prefix, _ = server["url"].(string)
		}
	}
	parameter := regexp.MustCompile(`\\\{[^\\]+\\\}`)
	operations := map[string]docsOperation{}
	paths, _ := doc.Root["paths"].(map[string]any)
	for template, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			operation, _ := raw.(map[string]any)
			id, _ := operation["operationId"].(string)
			if id == "" {
				continue
			}
			responses, _ := operation["responses"].(map[string]any)
			pattern := parameter.ReplaceAllString(regexp.QuoteMeta(prefix+template), `[^/]+`)
			operations[id] = docsOperation{
				method: strings.ToUpper(method), path: regexp.MustCompile("^" + pattern + "$"), responses: responses,
			}
		}
	}
	if len(operations) == 0 {
		t.Fatal("the spec lists no operations")
	}
	return docsSpec{doc: doc, operations: operations}
}

func (s docsSpec) responseSchema(example docsExample) (docsOperation, map[string]any, error) {
	operation, ok := s.operations[example.operation]
	if !ok {
		return docsOperation{}, nil, fmt.Errorf("%s: the spec has no operation %s", example.where, example.operation)
	}
	response, ok := operation.responses[strconv.Itoa(example.status)].(map[string]any)
	if !ok {
		return docsOperation{}, nil, fmt.Errorf("%s: %s documents no %d response",
			example.where, example.operation, example.status)
	}
	resolved, err := s.doc.Resolve(response)
	if err != nil {
		return docsOperation{}, nil, fmt.Errorf("%s: %v", example.where, err)
	}
	content, _ := resolved["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	if schema == nil {
		return docsOperation{}, nil, fmt.Errorf("%s: %s documents no JSON body for %d",
			example.where, example.operation, example.status)
	}
	return operation, schema, nil
}

// A marker precedes a sh block and its json response: <!-- run: createWallet 201 WALLET_ID=id -->.
type docsExample struct {
	where     string
	operation string
	status    int
	captures  [][2]string
	script    string
	response  any
}

var (
	docsMarkerAnywhere = regexp.MustCompile(`<!--\s*run\b`)
	docsMarkerStart    = regexp.MustCompile(`^\s*<!--\s*run\b`)
	docsMarker         = regexp.MustCompile(`^\s*<!--\s*run:(.*)-->\s*$`)
	docsCaptureRule    = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=(\S+)$`)
	docsFence          = regexp.MustCompile("^(\\s*)(`{3,}|~{3,})\\s*([A-Za-z0-9_-]*)")
)

func parseDocsExamples(page, markdown string) ([]docsExample, error) {
	lines := strings.Split(markdown, "\n")
	var (
		examples []docsExample
		open     *docsExample
	)
	for i := 0; i < len(lines); i++ {
		if docsMarkerStart.MatchString(lines[i]) {
			if open != nil {
				return nil, fmt.Errorf("%s: the marker has no sh block and json response", open.where)
			}
			marker := docsMarker.FindStringSubmatch(lines[i])
			fields := []string{}
			if marker != nil {
				fields = strings.Fields(marker[1])
			}
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s:%d: want <!-- run: <operationId> <status> [NAME=path ...] -->", page, i+1)
			}
			status, err := strconv.Atoi(fields[1])
			if err != nil {
				return nil, fmt.Errorf("%s:%d: status %q is not a number", page, i+1, fields[1])
			}
			open = &docsExample{
				where: fmt.Sprintf("%s:%d %s %d", page, i+1, fields[0], status), operation: fields[0], status: status,
			}
			for _, field := range fields[2:] {
				capture := docsCaptureRule.FindStringSubmatch(field)
				if capture == nil {
					return nil, fmt.Errorf("%s: capture %q is not NAME=path", open.where, field)
				}
				open.captures = append(open.captures, [2]string{capture[1], capture[2]})
			}
			continue
		}
		fence := docsFence.FindStringSubmatch(lines[i])
		if fence == nil {
			continue
		}
		indent, delimiter, language := fence[1], fence[2], fence[3]
		var body []string
		for i++; i < len(lines); i++ {
			if trimmed := strings.TrimSpace(lines[i]); strings.HasPrefix(trimmed, delimiter) &&
				strings.Trim(trimmed, delimiter[:1]) == "" {
				break
			}
			body = append(body, strings.TrimPrefix(lines[i], indent))
		}
		switch {
		case open == nil:
		case open.script == "" && language == "sh":
			open.script = strings.Join(body, "\n") + "\n"
		case open.script != "" && language == "json":
			if err := json.Unmarshal([]byte(strings.Join(body, "\n")), &open.response); err != nil {
				return nil, fmt.Errorf("%s: the json block is not JSON: %v", open.where, err)
			}
			examples = append(examples, *open)
			open = nil
		default:
			return nil, fmt.Errorf("%s: the marker takes a sh block, then its json response; found a %q block",
				open.where, language)
		}
	}
	if open != nil {
		return nil, fmt.Errorf("%s: the marker has no sh block and json response", open.where)
	}
	// A marker mid-line or inside a code block would be skipped without a word.
	if markers := len(docsMarkerAnywhere.FindAllStringIndex(markdown, -1)); markers != len(examples) {
		return nil, fmt.Errorf("%s: %d run markers, but %d stand on their own line outside a code block",
			page, markers, len(examples))
	}
	return examples, nil
}

// Every static check passes before the install starts.
func runDocsPage(t *testing.T, spec docsSpec, page, markdown string) error {
	t.Helper()
	examples, err := parseDocsExamples(page, markdown)
	if err != nil {
		return err
	}
	if len(examples) == 0 {
		return fmt.Errorf("%s has no run blocks", page)
	}
	for _, example := range examples {
		if _, _, err := spec.responseSchema(example); err != nil {
			return err
		}
	}
	install := startDocsInstall(t)
	vars := map[string]string{
		"FIATLESS_URL": install.url, "FIATLESS_KEY": docsExampleKey, "WEBHOOK_URL": docsWebhookURL,
	}
	for _, example := range examples {
		if err := install.run(spec, example, vars); err != nil {
			return err
		}
	}
	return nil
}

type docsInstall struct {
	url  string
	home string
	log  *docsExchangeLog
}

// A mainnet router over a migrated database used as the runtime role, with one funded signet network.
func startDocsInstall(t *testing.T) docsInstall {
	t.Helper()
	ctx := context.Background()
	ownerDB := testutil.NewPostgresDB(t)
	network := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	// The production seeders with the Bitcoin runtime's provisioning values, so pages show a real install.
	if err := builtins.Seed(ctx, repositories.NewRepositories(ownerDB)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	if err := provisioning.Seed(ctx, ownerDB, []provisioning.Network{{
		BlockchainID: network, Namespace: bitcoinruntime.Namespace, Reference: bitcoinruntime.SignetReference,
		NativeDecimals: bitcoinruntime.NativeDecimals, RequiredConfirmations: 6,
		ProvisioningReason: "canonical Bitcoin provisioning", VerificationSource: "provisioning:bitcoin",
	}}, ""); err != nil {
		t.Fatalf("provision signet: %v", err)
	}
	seed, err := os.ReadFile("testdata/docs_seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, ownerDB, string(seed))

	runtimeDB := openRuntimeDatabase(t, ownerDB)
	// The Bitcoin chain's manager, node-less: it derives the address createWallet answers with.
	manager := bitcoinwallets.NewWalletManager(bipwallet.NewBIP86KeyGenerator(docsMnemonic, ""),
		repositories.NewRepositories(runtimeDB), models.BitcoinSignet, btcaddress.P2TR)
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize the wallet manager: %v", err)
	}
	treasury, err := manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	testutil.BindTreasury(t, ownerDB, network, treasury.GetAddress().String())
	store, err := repositories.NewSQLExternalAPIStore(runtimeDB, []uuid.UUID{network},
		map[uuid.UUID]repositories.DepositAddressSource{network: {AddressType: "p2tr",
			Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
				created, err := manager.CreateWallet(ctx, tx, id)
				if err != nil {
					return "", err
				}
				return created.GetAddress().String(), nil
			}}},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: network, Standard: models.AssetStandardNative,
			DepositEnabled: true, WithdrawalEnabled: true,
		}})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(docsExampleKey))
	keys := fmt.Sprintf(`[{"id":"docs","sha256":"%s","scopes":["ledger:read","wallets:write","payouts:write","webhooks:manage"]}]`,
		hex.EncodeToString(digest[:]))
	webhookConfig := config.WebhookConfig{SigningKey: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))}
	router := newRouter(&app.App{Config: &config.Config{
		Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: keys}, Webhooks: webhookConfig,
	}}, publicapi.NewHandler(store, webhookConfig))
	log := &docsExchangeLog{}
	server := httptest.NewServer(log.wrap(router))
	t.Cleanup(server.Close)

	return docsInstall{url: server.URL, home: t.TempDir(), log: log}
}

// Runs the block under sh -e with the real curl; exactly one request, answered as the marker says.
func (install docsInstall) run(spec docsSpec, example docsExample, vars map[string]string) error {
	operation, schema, err := spec.responseSchema(example)
	if err != nil {
		return err
	}
	// HOME is empty so no ~/.curlrc changes the request.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + install.home}
	for name, value := range vars {
		env = append(env, name+"="+value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "sh", "-e", "-c", example.script)
	command.Env = env
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s: the block failed: %v: %s", example.where, err, stderr.String())
	}
	exchanges := install.log.take()
	if len(exchanges) != 1 {
		return fmt.Errorf("%s: the block made %d requests, want exactly one", example.where, len(exchanges))
	}
	sent := exchanges[0]
	if sent.method != operation.method || !operation.path.MatchString(sent.path) {
		return fmt.Errorf("%s: the block called %s %s, which is not %s", example.where, sent.method, sent.path, example.operation)
	}
	if sent.status != example.status {
		return fmt.Errorf("%s: the server answered %d, the marker says %d: %s",
			example.where, sent.status, example.status, stdout.String())
	}
	var body any
	if err := json.Unmarshal(stdout.Bytes(), &body); err != nil {
		return fmt.Errorf("%s: the response is not JSON: %v: %s", example.where, err, stdout.String())
	}
	if problems := spec.doc.Validate(body, schema, "$"); len(problems) > 0 {
		return fmt.Errorf("%s: the response breaks the spec:\n%s", example.where, strings.Join(problems, "\n"))
	}
	var problems []string
	compareDocsExample(example.response, body, "$", &problems)
	if len(problems) > 0 {
		var pretty bytes.Buffer
		_ = json.Indent(&pretty, stdout.Bytes(), "", "  ")
		return fmt.Errorf("%s: the page's JSON differs from the response:\n%s\nthe server sent:\n%s",
			example.where, strings.Join(problems, "\n"), pretty.String())
	}
	for _, capture := range example.captures {
		value, err := docsCapture(body, capture[1])
		if err != nil {
			return fmt.Errorf("%s: %s=%s: %v", example.where, capture[0], capture[1], err)
		}
		vars[capture[0]] = value
	}
	return nil
}

// Standard Webhooks' form: whsec_ and the base64 of 32 key bytes.
var docsSecret = regexp.MustCompile(`^whsec_[A-Za-z0-9+/]{43}=$`)

// Keys and types always; ids, times and secrets by format; everything else by value.
func compareDocsExample(shown, sent any, path string, problems *[]string) {
	report := func(format string, args ...any) {
		*problems = append(*problems, path+": "+fmt.Sprintf(format, args...))
	}
	switch shown := shown.(type) {
	case map[string]any:
		object, ok := sent.(map[string]any)
		if !ok {
			report("the page shows an object, the server sent %s", docsJSON(sent))
			return
		}
		keys := map[string]bool{}
		for key := range shown {
			keys[key] = true
		}
		for key := range object {
			keys[key] = true
		}
		names := make([]string, 0, len(keys))
		for key := range keys {
			names = append(names, key)
		}
		sort.Strings(names)
		for _, key := range names {
			shownValue, onPage := shown[key]
			sentValue, inResponse := object[key]
			switch {
			case !inResponse:
				*problems = append(*problems, path+"."+key+": the page shows a field the server did not send")
			case !onPage:
				*problems = append(*problems, path+"."+key+": the server sent a field the page does not show")
			default:
				compareDocsExample(shownValue, sentValue, path+"."+key, problems)
			}
		}
	case []any:
		items, ok := sent.([]any)
		if !ok || len(items) != len(shown) {
			report("the page shows %d items, the server sent %s", len(shown), docsJSON(sent))
			return
		}
		for i := range shown {
			compareDocsExample(shown[i], items[i], fmt.Sprintf("%s[%d]", path, i), problems)
		}
	case string:
		text, ok := sent.(string)
		kind := docsFormat(shown)
		switch {
		case !ok || kind == "" && text != shown:
			report("the page shows %q, the server sent %s", shown, docsJSON(sent))
		case kind != "" && (docsFormat(text) != kind || kind == "secret" && !docsSecret.MatchString(text)):
			report("the page shows a %s, the server sent %q", kind, text)
		}
	default:
		if !reflect.DeepEqual(shown, sent) {
			report("the page shows %s, the server sent %s", docsJSON(shown), docsJSON(sent))
		}
	}
}

func docsFormat(text string) string {
	if _, err := uuid.Parse(text); err == nil && len(text) == 36 {
		return "uuid"
	}
	if strings.HasPrefix(text, "whsec_") {
		return "secret"
	}
	if _, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return "time"
	}
	return ""
}

func docsCapture(body any, path string) (string, error) {
	value := body
	for _, part := range strings.Split(path, ".") {
		switch node := value.(type) {
		case map[string]any:
			next, ok := node[part]
			if !ok {
				return "", fmt.Errorf("the response has no %s", path)
			}
			value = next
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(node) {
				return "", fmt.Errorf("the response has no %s", path)
			}
			value = node[index]
		default:
			return "", fmt.Errorf("the response has no %s", path)
		}
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("the response's %s is %s, not a string", path, docsJSON(value))
	}
	return text, nil
}

func docsJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}

type docsExchange struct {
	method, path string
	status       int
}

// Records each request when its status is written, before any byte reaches curl.
type docsExchangeLog struct {
	mu   sync.Mutex
	seen []docsExchange
}

func (l *docsExchangeLog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &docsStatusWriter{ResponseWriter: w, record: func(status int) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.seen = append(l.seen, docsExchange{method: r.Method, path: r.URL.Path, status: status})
		}}
		next.ServeHTTP(writer, r)
		if !writer.recorded {
			writer.WriteHeader(http.StatusOK)
		}
	})
}

func (l *docsExchangeLog) take() []docsExchange {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := l.seen
	l.seen = nil
	return seen
}

type docsStatusWriter struct {
	http.ResponseWriter
	record   func(int)
	recorded bool
}

func (w *docsStatusWriter) WriteHeader(status int) {
	if !w.recorded {
		w.recorded = true
		w.record(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *docsStatusWriter) Write(body []byte) (int, error) {
	if !w.recorded {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}
