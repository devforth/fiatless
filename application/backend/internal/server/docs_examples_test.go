package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/app"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
	bitcoinwallets "fiatless/internal/wallets/bitcoin"
	btcaddress "fiatless/pkg/blockchains/bitcoin/address"
	bipwallet "fiatless/pkg/wallet"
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
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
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
		{name: "a wrong field", old: `"status": "active"`, new: `"status": "failed"`,
			want: `getWallet 200: the page's JSON differs from the response:` + "\n" + `$.status: the page shows "failed", the server sent "active"`},
		{name: "a renamed field", old: `"updated_at": "2026-09-24T09:00:01Z"`, new: `"updated": "2026-09-24T09:00:01Z"`,
			want: "$.updated: the page shows a field the server did not send\n$.updated_at: the server sent a field the page does not show"},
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
			walletStatus := s.doc.Root["components"].(map[string]any)["schemas"].(map[string]any)["WalletStatus"]
			walletStatus.(map[string]any)["enum"] = []any{"queued"}
		}, want: `getWallet 200: the response breaks the spec:` + "\n" + `$.status: enum: "active" is not one of ["queued"]`},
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
			want: `createWallet 202: capture "wallet_id=id" is not NAME=path`},
		{name: "a marker without its blocks", old: "<!-- run: getWithdrawal 200 -->",
			new:  "<!-- run: getWithdrawal 200 -->\n<!-- run: getWithdrawal 200 -->",
			want: "getWithdrawal 200: the marker has no sh block and json response"},
		{name: "a marker the parser skips", old: "<!-- run: getWithdrawal 200 -->", new: "Read it back. <!-- run: getWithdrawal 200 -->",
			want: "docs_example_fixture.md: 7 run markers, but 6 stand on their own line outside a code block"},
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
}

func TestDocsExampleComparison(t *testing.T) {
	sent := map[string]any{
		"id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f", "created_at": "2026-09-24T12:34:56.123456Z",
		"secret": "whsec_" + strings.Repeat("ab", 32), "amount": "0.5", "tag": nil, "items": []any{1.0},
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

// A marker precedes a sh block and its json response: <!-- run: createWallet 202 WALLET_ID=id -->.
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
	url      string
	home     string
	log      *docsExchangeLog
	allocate func() error
}

// A mainnet router over a migrated database used as the runtime role, with one funded signet network.
func startDocsInstall(t *testing.T) docsInstall {
	t.Helper()
	ctx := context.Background()
	ownerDB := testutil.NewPostgresDB(t)
	network := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	// The production seeders with the Bitcoin runtime's provisioning values, so pages show a real install.
	if err := constants.InitDatabaseData(ctx, repositories.NewRepositories(ownerDB)); err != nil {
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
	store, err := repositories.NewSQLExternalAPIStore(runtimeDB, []uuid.UUID{network},
		map[uuid.UUID]string{network: "p2tr"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: network, Standard: models.AssetStandardNative, AllowlistRevision: 1,
			DepositEnabled: true, WithdrawalEnabled: true,
		}})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(docsExampleKey))
	keys := fmt.Sprintf(`[{"id":"docs","sha256":"%s","scopes":["ledger:read","wallets:write","withdrawals:write","webhooks:manage"]}]`,
		hex.EncodeToString(digest[:]))
	webhookConfig := config.WebhookConfig{SigningKey: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))}
	router := newRouter(&app.App{Config: &config.Config{
		Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: keys}, Webhooks: webhookConfig,
	}}, publicapi.NewHandler(store, webhookConfig))
	log := &docsExchangeLog{}
	server := httptest.NewServer(log.wrap(router))
	t.Cleanup(server.Close)

	// The Bitcoin chain's allocator over a node-less manager: the allocation cycle getWallet needs.
	manager := bitcoinwallets.NewWalletManager(bipwallet.NewBIP86KeyGenerator(docsMnemonic, ""), nil,
		repositories.NewRepositories(runtimeDB), models.BitcoinSignet, btcaddress.P2TR)
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize the wallet manager: %v", err)
	}
	allocator, err := walletallocation.NewManagerAllocator(network, "p2tr",
		func(ctx context.Context, id uuid.UUID) (string, error) {
			created, err := manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			return created.GetAddress().String(), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := walletallocation.NewRegistry(allocator)
	if err != nil {
		t.Fatal(err)
	}
	allocations, err := walletallocation.NewSQLStore(runtimeDB)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := walletallocation.NewWorker(allocations, registry, walletallocation.Config{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return docsInstall{url: server.URL, home: t.TempDir(), log: log, allocate: func() error {
		for {
			if worked, err := worker.RunOnce(ctx); err != nil || !worked {
				return err
			}
		}
	}}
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
	if err := install.allocate(); err != nil {
		return fmt.Errorf("%s: the allocation cycle after the block failed: %v", example.where, err)
	}
	return nil
}

var docsSecret = regexp.MustCompile(`^whsec_[0-9a-f]{64}$`)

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
