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
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app"
	btcaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	bipwallet "github.com/devforth/fiatless/application/backend/internal/wallet"
	bitcoinwallets "github.com/devforth/fiatless/application/backend/internal/wallets/bitcoin"
)

const (
	docsExamplePage = "../../../frontend/docs-site/quickstart.md"
	docsExampleKey  = "fiatless-docs-example-key"
	// The page shows this URL in the endpoint a block registers.
	docsWebhookURL = "https://example.com/fiatless/events"
	// BIP-39's public test mnemonic: the page shows the addresses it derives.
	docsMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
)

// Each run block of the quickstart, through the real router: the call its marker names, answered as the page shows and
// as the spec documents.
func TestDocsExamples(t *testing.T) {
	markdown, err := os.ReadFile(docsExamplePage)
	if err != nil {
		t.Fatal(err)
	}
	examples, err := parseDocsExamples(docsExamplePage, string(markdown))
	if err != nil {
		t.Fatal(err)
	}
	if len(examples) == 0 {
		t.Fatalf("%s has no run blocks", docsExamplePage)
	}
	spec, install := loadDocsSpec(t), startDocsInstall(t)
	vars := map[string]string{
		"FIATLESS_URL": install.url, "FIATLESS_KEY": docsExampleKey, "WEBHOOK_URL": docsWebhookURL,
	}
	for _, example := range examples {
		if err := install.run(spec, example, vars); err != nil {
			t.Fatal(err)
		}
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
	network := chainids.GetBitcoinBlockchainID(models.BitcoinSignet)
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
	for part := range strings.SplitSeq(path, ".") {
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
