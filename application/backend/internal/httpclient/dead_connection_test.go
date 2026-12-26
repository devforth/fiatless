package httpclient

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.TrustTestTLS()
	if err != nil {
		fmt.Fprintln(os.Stderr, "trust the test TLS certificate:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// Over TLS it speaks HTTP/2, as every public node and API the app reaches over TLS does; in plain text HTTP/1.1.
func answeringNode(t *testing.T, overTLS bool) *httptest.Server {
	t.Helper()
	node := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		_, _ = writer.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	if overTLS {
		node.EnableHTTP2 = true
		node.StartTLS()
	} else {
		node.Start()
	}
	t.Cleanup(node.Close)
	return node
}

func getter(client *http.Client, url string, protoMajor int) func(context.Context) error {
	return func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			return err
		}
		if response.ProtoMajor != protoMajor {
			return fmt.Errorf("answered over %s, want HTTP/%d", response.Proto, protoMajor)
		}
		return nil
	}
}

// Every client the app builds dials through one of these two: the restricted transport or the shared one.
func TestAConnectionThatStopsAnsweringIsReplacedWithinTheBound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		transport func() http.RoundTripper
		overTLS   bool
	}{
		{"restricted, HTTP/2", func() http.RoundTripper { return NewRestrictedTransport(true) }, true},
		{"shared, HTTP/2", func() http.RoundTripper { return NewRateLimitedTransport(0, nil) }, true},
		{"restricted, HTTP/1.1", func() http.RoundTripper { return NewRestrictedTransport(true) }, false},
		{"shared, HTTP/1.1", func() http.RoundTripper { return NewRateLimitedTransport(0, nil) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := answeringNode(t, tc.overTLS)
			proxy := testutil.NewBlackhole(t, node.Listener.Addr().String())
			url, protoMajor := "http://"+proxy.Addr, 1
			if tc.overTLS {
				url, protoMajor = "https://"+proxy.Addr, 2
			}
			client := &http.Client{Transport: tc.transport()}
			proxy.RequireRecovery(t, 2*time.Second, getter(client, url, protoMajor))
		})
	}
}

// Each opens a connection of its own, around the checked transports.
var ownConnection = regexp.MustCompile(`^(net/http\.(Get|Head|Post|PostForm|DefaultClient|DefaultTransport)|` +
	`(net|crypto/tls)\.Dial\w*|google\.golang\.org/grpc\.(NewClient|Dial(Context)?|WithKeepaliveParams)|` +
	`github\.com/ethereum/go-ethereum/(ethclient|rpc)\.Dial\w*|` +
	`github\.com/gagliardetto/solana-go/rpc(\.New(With(Headers|Commitment|Timeout\w*))?|/jsonrpc\.NewClient))$`)

// The shared client that may call one, each with its own dead-connection test.
var sharedClient = map[string]string{
	"google.golang.org/grpc.WithKeepaliveParams":      "internal/grpcclient/keepalive.go",
	"github.com/ethereum/go-ethereum/rpc.DialOptions": "internal/blockchains/ethereum/utils/client/jsonrpc.go",
	"google.golang.org/grpc.NewClient":                "internal/grpcclient/keepalive.go",
}

// Test support, which the binary never links.
var testSupport = []string{"internal/testutil/", "internal/mainnetcorpus/"}

// A client built any other way keeps a dead connection until the kernel gives up on it, about 16 minutes: each
// http.Client is a literal that names its Transport, no http.Transport is built here, and no library opens a connection
// of its own.
func TestEveryOutboundClientDialsThroughTheCheckedTransports(t *testing.T) {
	scanned := 0
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		name := strings.TrimPrefix(filepath.ToSlash(path), "../../")
		inside := func(dir string) bool { return strings.HasPrefix(name, dir) }
		if err != nil || entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			inside("internal/httpclient/") || slices.ContainsFunc(testSupport, inside) {
			return err
		}
		scanned++
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		imports := map[string]string{}
		for _, spec := range file.Imports {
			importPath, _ := strconv.Unquote(spec.Path.Value)
			local := importPath[strings.LastIndex(importPath, "/")+1:]
			if spec.Name != nil {
				local = spec.Name.Name
			}
			imports[local] = importPath
		}
		// An imported package's name in full: net/http.Client.
		imported := func(expr ast.Expr) string {
			if selector, ok := expr.(*ast.SelectorExpr); ok {
				if local, ok := selector.X.(*ast.Ident); ok && imports[local.Name] != "" {
					return imports[local.Name] + "." + selector.Sel.Name
				}
			}
			return ""
		}
		// Where a type only names a pointer, or a literal gives the client its transport; anywhere else it builds one.
		checked := map[ast.Expr]bool{}
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.StarExpr:
				checked[node.X] = true
			case *ast.CompositeLit:
				checked[node.Type] = imported(node.Type) == "net/http.Client" &&
					slices.ContainsFunc(node.Elts, func(element ast.Expr) bool {
						field, ok := element.(*ast.KeyValueExpr)
						return ok && fmt.Sprint(field.Key) == "Transport" && fmt.Sprint(field.Value) != "nil"
					})
			case *ast.SelectorExpr:
				used := imported(node)
				if (used == "net/http.Client" || used == "net/http.Transport") && !checked[node] ||
					ownConnection.MatchString(used) && sharedClient[used] != name {
					t.Errorf("%s:%d: %s goes around the transports of internal/httpclient", name,
						files.Position(node.Pos()).Line, used)
				}
			}
			return true
		})
		return nil
	})
	if err != nil || scanned < 100 {
		t.Fatalf("scanned %d source files: %v", scanned, err)
	}
}

func TestAHealthyConnectionOutlivesItsHealthChecks(t *testing.T) {
	t.Parallel()
	node := answeringNode(t, true)
	proxy := testutil.NewBlackhole(t, node.Listener.Addr().String())
	call := getter(&http.Client{Transport: NewRestrictedTransport(true)}, "https://"+proxy.Addr, 2)
	ctx := t.Context()
	started := time.Now()
	for range 300 {
		if err := call(ctx); err != nil {
			t.Fatalf("a call to a healthy node: %v", err)
		}
	}
	t.Logf("300 calls took %s", time.Since(started).Round(time.Millisecond))
	// Idle past a ping and its answer.
	time.Sleep(testutil.DeadConnectionBound)
	if err := call(ctx); err != nil {
		t.Fatalf("a call after the idle: %v", err)
	}
	if proxy.Dials() != 1 {
		t.Fatalf("301 calls to a healthy node dialled %d connections, want 1", proxy.Dials())
	}
}
