package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const childEnv = "FIATLESS_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "1" {
		composeRetryFirst, composeRetryCeiling = 50*time.Millisecond, 200*time.Millisecond
		// The parent's fake DNS server, so the child can be booted before its node's name resolves.
		server := os.Getenv("FIATLESS_TEST_DNS")
		net.DefaultResolver = &net.Resolver{PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "udp", server)
			}}
		main()
		os.Exit(0)
	}
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// The restart policy acts on exit: a process booted before DNS answered exits by name once its chain composes.
func TestAProcessBootedBeforeDNSExitsForARestartOnceItsChainComposes(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	node := httptest.NewServer(bitcoinNode())
	t.Cleanup(node.Close)
	var resolving atomic.Bool
	dns := fakeDNS(t, &resolving)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(node.URL, "http://"))
	if err != nil {
		t.Fatalf("read the node's port: %v", err)
	}

	child := exec.Command(os.Args[0])
	child.Env = []string{
		childEnv + "=1",
		"FIATLESS_TEST_DNS=" + dns,
		"PATH=" + os.Getenv("PATH"),
		"DATABASE_DSN=" + testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole),
		"MODE=testnet",
		"PORT=0",
		"API_AUTH_KEYS_JSON=" + apiKeys(),
		"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43),
		"BITCOIN_WALLET_MNEMONIC=" + testutil.PrivateMnemonic,
		"BITCOIN_NODE_URL=http://bitcoind.fiatless.test:" + port,
		// Every network requires one; a closed local port, never a public index.
		"BITCOIN_HISTORY_INDEX_URL=http://127.0.0.1:1",
	}
	output := &lockedBuffer{}
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatalf("start the process: %v", err)
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = child.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-exited
	})

	for deadline := time.Now().Add(60 * time.Second); strings.Count(output.String(), "chain waiting to compose") < 3 ||
		!strings.Contains(output.String(), "server misbehaving"); time.Sleep(20 * time.Millisecond) {
		select {
		case <-exited:
			t.Fatalf("the process exited (%v) while its node's name did not resolve:\n%s", waitErr, output)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no retry of the chain DNS left out within 60s:\n%s", output)
		}
	}
	resolving.Store(true)

	select {
	case <-exited:
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) || exit.ExitCode() != recomposeExitCode {
			t.Fatalf("the process ended with %v, want exit code %d:\n%s", waitErr, recomposeExitCode, output)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("the process did not exit within 60s of its node's name resolving:\n%s", output)
	}
	if !strings.Contains(output.String(), "Exiting for a restart: a chain left out at startup composes now") ||
		!strings.Contains(output.String(), ": Bitcoin") {
		t.Fatalf("the exit does not name its reason and chain:\n%s", output)
	}
}

// A reporter asked for the version gets it from the binary alone: no environment, no database.
func TestTheVersionCommandNamesTheBuildBeforeAnyConfiguration(t *testing.T) {
	child := exec.Command(os.Args[0], "version")
	child.Env = []string{childEnv + "=1"}
	output, err := child.CombinedOutput()
	if err != nil || !regexp.MustCompile(`^fiatless \S+ \S+\n$`).Match(output) {
		t.Fatalf("fiatless version = %q, %v; want its release and commit on one line", output, err)
	}
}

// The image stamps its release with -X, and a name that misses its variable links without a word: build with the
// Dockerfile's own flags and ask the binary.
func TestTheImageBuildStampsTheVersionCommand(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	flags := regexp.MustCompile(`-ldflags="([^"]*)"`).FindStringSubmatch(strings.ReplaceAll(string(dockerfile), "\\\n", ""))
	if flags == nil {
		t.Fatal("the Dockerfile's go build passes no -ldflags")
	}
	ldflags := strings.NewReplacer("${FIATLESS_VERSION}", "v9.9.9-test", "${FIATLESS_COMMIT}", "0123abc").Replace(flags[1])
	binary := filepath.Join(t.TempDir(), "fiatless")
	if output, err := exec.Command("go", "build", "-ldflags", ldflags, "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build -ldflags %q: %v\n%s", ldflags, err, output)
	}
	output, err := exec.Command(binary, "version").CombinedOutput()
	if err != nil || string(output) != "fiatless v9.9.9-test 0123abc\n" {
		t.Fatalf("the stamped build's fiatless version = %q, %v; want fiatless v9.9.9-test 0123abc", output, err)
	}
}

// Every input a command needs is in its dependencies: a missing one would be a nil call at run time.
func TestTheTerminalDoorsGetEveryDependency(t *testing.T) {
	deps := operatorDependencies(&config.Config{Mode: config.ModeTestnet}, nil)
	if deps.TokenReaders == nil || deps.ReanchorNodes == nil {
		t.Fatalf("operator dependencies = %+v, want every one set", deps)
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// Answers every query SERVFAIL, Go's "server misbehaving", until resolving; then 127.0.0.1 for any name.
func fakeDNS(t *testing.T, resolving *atomic.Bool) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for DNS: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		query := make([]byte, 512)
		for {
			n, from, err := conn.ReadFrom(query)
			if err != nil {
				return
			}
			if answer := dnsAnswer(query[:n], resolving.Load()); answer != nil {
				_, _ = conn.WriteTo(answer, from)
			}
		}
	}()
	return conn.LocalAddr().String()
}

func dnsAnswer(query []byte, resolving bool) []byte {
	end := 12
	for end < len(query) && query[end] != 0 {
		end += int(query[end]) + 1
	}
	// The root label, then QTYPE and QCLASS.
	end += 5
	if end > len(query) {
		return nil
	}
	answer := append([]byte{}, query[:end]...)
	answer[2] = 0x80 | query[2]&0x01
	answer[3] = 0x80
	clear(answer[6:12])
	if !resolving {
		answer[3] |= 2
		return answer
	}
	if binary.BigEndian.Uint16(query[end-4:]) == 1 {
		binary.BigEndian.PutUint16(answer[6:], 1)
		answer = append(answer, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
	}
	return answer
}

// Enough of bitcoind for a signet chain to compose.
func bitcoinNode() http.Handler {
	genesis := "00000008819873e925422c1ff0f99f7c" + strings.Repeat("0", 32)
	// Every network proves the header it anchors on: a real signet block there.
	anchorHeight, anchor, anchorHeader := testutil.BitcoinAnchor(false)
	hash := func(height uint64) string {
		switch height {
		case 0:
			return genesis
		case anchorHeight:
			return anchor
		}
		return fmt.Sprintf("%064x", height)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "getblockcount":
			result = testutil.BitcoinAnchorTip(false)
		case "getnetworkinfo":
			result = map[string]any{"version": 250000}
		case "getblockchaininfo":
			result = map[string]any{"pruned": false}
		case "getblockhash":
			height, _ := request.Params[0].(float64)
			result = hash(uint64(height))
		case "getblock":
			id, _ := request.Params[0].(string)
			if id == anchor {
				result = anchorHeader
				break
			}
			height := uint64(0)
			if id != genesis {
				height, _ = strconv.ParseUint(strings.TrimLeft(id, "0"), 16, 64)
			}
			result = map[string]any{
				"hash": id, "height": height, "time": 1700000000,
				"previousblockhash": hash(height - 1), "tx": []any{},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil, "id": request.ID})
	})
}

func apiKeys() string {
	digest := sha256.Sum256([]byte("main-test-secret"))
	return fmt.Sprintf(`[{"id":"main-test","sha256":%q,"scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
}
