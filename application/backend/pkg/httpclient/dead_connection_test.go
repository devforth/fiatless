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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"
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

// A client built any other way keeps a dead connection until the kernel gives up on it, about 16 minutes.
func TestEveryOutboundClientDialsThroughTheCheckedTransports(t *testing.T) {
	scanned := 0
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		relative, err := filepath.Rel("../..", path)
		if err != nil {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		bypasses, testSupport, err := outboundBypasses(filepath.ToSlash(relative), source)
		if err != nil || testSupport {
			return err
		}
		scanned++
		for _, bypass := range bypasses {
			t.Error(bypass)
		}
		return nil
	})
	if err != nil || scanned < 100 {
		t.Fatalf("scanned %d source files: %v", scanned, err)
	}
}

const (
	netHTTP       = "net/http"
	gethRPC       = "github.com/ethereum/go-ethereum/rpc"
	solanaJSONRPC = "github.com/gagliardetto/solana-go/rpc/jsonrpc"
	xrplRPC       = "github.com/Peersyst/xrpl-go/xrpl/rpc"
)

// Each dials on a client of its own.
var ownClient = map[string][]string{
	netHTTP: {"Get", "Head", "Post", "PostForm"},
	"github.com/ethereum/go-ethereum/ethclient": {"Dial", "DialContext"},
	gethRPC: {"Dial", "DialContext", "DialHTTP", "DialWebsocket", "DialWebsocketWithDialer", "DialIPC"},
	"github.com/gagliardetto/solana-go/rpc": {"New", "NewWithHeaders", "NewWithCommitment", "NewWithTimeout",
		"NewWithTimeoutAndCommitment"},
	solanaJSONRPC: {"NewClient"},
	"github.com/gagliardetto/solana-go/rpc/ws":   {"Connect", "ConnectWithOptions"},
	"github.com/Peersyst/xrpl-go/xrpl/websocket": {"NewClient"},
	"google.golang.org/grpc":                     {"NewClient", "Dial", "DialContext"},
}

// Each dials on a client of its own unless handed one through this option.
var clientOption = map[string]map[string]string{
	gethRPC: {"DialOptions": "WithHTTPClient"},
	xrplRPC: {"NewClientConfig": "WithHTTPClient"},
}

// A literal of each that leaves this field nil gets its package's default client.
var clientField = map[string]map[string]string{
	netHTTP:       {"Client": "Transport"},
	solanaJSONRPC: {"RPCClientOpts": "HTTPClient"},
}

// Reports, by line, each client the file builds outside pkg/httpclient and pkg/grpcclient; test support is skipped.
func outboundBypasses(path string, source []byte) ([]string, bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, source, 0)
	if err != nil {
		return nil, false, err
	}
	imports := map[string]string{}
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		if importPath == "testing" {
			return nil, true, nil
		}
		name := importPath[strings.LastIndex(importPath, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		imports[name] = importPath
	}
	// A local variable named like a package resolves to an object, so it is not taken for the package.
	qualified := func(expr ast.Expr) (string, string) {
		if selector, ok := expr.(*ast.SelectorExpr); ok {
			if ident, ok := selector.X.(*ast.Ident); ok && ident.Obj == nil {
				return imports[ident.Name], selector.Sel.Name
			}
		}
		return "", ""
	}
	isNil := func(expr ast.Expr) bool {
		ident, ok := expr.(*ast.Ident)
		return ok && ident.Name == "nil"
	}
	var bypasses []string
	refuse := func(node ast.Node, format string, args ...any) {
		bypasses = append(bypasses, fmt.Sprintf("%s:%d: %s", path, fset.Position(node.Pos()).Line, fmt.Sprintf(format, args...)))
	}
	var parents []ast.Node
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			parents = parents[:len(parents)-1]
			return true
		}
		var parent ast.Node
		if len(parents) > 0 {
			parent = parents[len(parents)-1]
		}
		parents = append(parents, node)
		switch node := node.(type) {
		case *ast.CompositeLit:
			pkg, name := qualified(node.Type)
			field, checked := clientField[pkg][name]
			if checked && !slices.ContainsFunc(node.Elts, func(element ast.Expr) bool {
				pair, ok := element.(*ast.KeyValueExpr)
				if !ok {
					return false
				}
				key, ok := pair.Key.(*ast.Ident)
				return ok && key.Name == field && !isNil(pair.Value)
			}) {
				refuse(node, "a %s literal without %s gets its package's default client", name, field)
			}
		case *ast.CallExpr:
			pkg, name := qualified(node.Fun)
			switch {
			case slices.Contains(ownClient[pkg], name) && !(pkg == "google.golang.org/grpc" &&
				strings.HasPrefix(path, "pkg/grpcclient/")):
				refuse(node, "%s.%s dials on a client of its own; dial through pkg/httpclient or pkg/grpcclient", pkg, name)
			case clientOption[pkg][name] != "" && !slices.ContainsFunc(node.Args, func(argument ast.Expr) bool {
				call, ok := argument.(*ast.CallExpr)
				if !ok {
					return false
				}
				optionPkg, option := qualified(call.Fun)
				return optionPkg == pkg && option == clientOption[pkg][name]
			}):
				refuse(node, "%s.%s without %s dials on a client of its own", pkg, name, clientOption[pkg][name])
			case pkg == solanaJSONRPC && name == "NewClientWithOpts" && len(node.Args) == 2 && isNil(node.Args[1]):
				refuse(node, "%s.%s with nil options dials on a client of its own", pkg, name)
			}
		case *ast.SelectorExpr:
			pkg, name := qualified(node)
			switch {
			case pkg == netHTTP && name == "DefaultClient":
				refuse(node, "http.DefaultClient dials on http.DefaultTransport")
			case pkg == netHTTP && name == "DefaultTransport" && path != "pkg/httpclient/transport.go":
				refuse(node, "http.DefaultTransport has no health check")
			case pkg == netHTTP && (name == "Client" || name == "Transport") ||
				pkg == "golang.org/x/net/http2" && name == "Transport":
				if _, pointer := parent.(*ast.StarExpr); pointer {
					break
				}
				if literal, ok := parent.(*ast.CompositeLit); ok && literal.Type == node && pkg == netHTTP &&
					name == "Client" {
					break
				}
				refuse(node, "a %s.%s value outside pkg/httpclient dials without the health check", pkg, name)
			}
		}
		return true
	})
	return bypasses, false, nil
}

func TestTheOutboundGuardRefusesEveryClientBuiltAroundTheCheckedTransports(t *testing.T) {
	const header = `package probe

import (
	"context"
	"net/http"
	nethttp "net/http"
	"time"

	"fiatless/pkg/grpcclient"
	"fiatless/pkg/httpclient"
	xrplrpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
	xrplws "github.com/Peersyst/xrpl-go/xrpl/websocket"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/gagliardetto/solana-go/rpc/ws"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
)

`
	for _, tc := range []struct {
		code, path string
		refused    bool
	}{
		{code: `func probe() any { return &http.Client{Timeout: time.Second} }`, refused: true},
		{code: `func probe() any { return http.Client{CheckRedirect: nil} }`, refused: true},
		{code: `func probe() any { return &http.Client{Transport: nil} }`, refused: true},
		{code: `func probe() any { return &nethttp.Client{} }`, refused: true},
		{code: `func probe() any { return new(http.Client) }`, refused: true},
		{code: `func probe() any { var c http.Client; return &c }`, refused: true},
		{code: `type holder struct{ client http.Client }`, refused: true},
		{code: `func probe() any { return []http.Client{{}} }`, refused: true},
		{code: `func probe() any { return new(http.Transport) }`, refused: true},
		{code: `func probe() any { return &http.Transport{} }`, refused: true},
		{code: `func probe() any { return http.DefaultClient }`, refused: true},
		{code: `func probe() any { return http.DefaultTransport }`, refused: true},
		{code: `func probe() any { r, _ := http.Get("http://node"); return r }`, refused: true},
		{code: `func probe() any { c, _ := ethclient.Dial("http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := ethclient.DialContext(context.Background(), "http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.Dial("http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.DialHTTP("http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.DialContext(context.Background(), "http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.DialWebsocket(context.Background(), "ws://node", ""); return c }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.DialOptions(context.Background(), "http://node"); return c }`, refused: true},
		{code: `func probe() any {
			c, _ := gethrpc.DialOptions(context.Background(), "http://node", gethrpc.WithHeader("k", "v"))
			return c
		}`, refused: true},
		{code: `func probe() any { return solanarpc.New("http://node") }`, refused: true},
		{code: `func probe() any { return solanarpc.NewWithTimeout("http://node", time.Second) }`, refused: true},
		{code: `func probe() any { return jsonrpc.NewClient("http://node") }`, refused: true},
		{code: `func probe() any { return jsonrpc.NewClientWithOpts("http://node", nil) }`, refused: true},
		{code: `func probe() any { return jsonrpc.NewClientWithOpts("http://node", &jsonrpc.RPCClientOpts{}) }`, refused: true},
		{code: `func probe() any { c, _ := xrplrpc.NewClientConfig("http://node"); return c }`, refused: true},
		{code: `func probe() any { c, _ := grpc.NewClient("node:50051"); return c }`, refused: true},
		{code: `func probe() any { c, _ := grpc.Dial("node:50051"); return c }`, refused: true},
		{code: `func probe() any { return &http2.Transport{} }`, refused: true},
		{code: `func probe() any { return &http.Client{Transport: new(http2.Transport)} }`, refused: true},
		{code: `func probe() any { c, _ := ws.Connect(context.Background(), "ws://node"); return c }`, refused: true},
		{code: `func probe() any { return xrplws.NewClient(*xrplws.NewClientConfig()) }`, refused: true},

		{code: `func probe() any { return &http.Client{Transport: httpclient.DefaultTransport} }`},
		{code: `func probe(r *http.Request) any { w, _ := (&http.Client{Transport: httpclient.NewTransport()}).Do(r); return w }`},
		{code: `func probe(c *http.Client) *http.Client { var t *http.Transport; _ = t; return c }`},
		{code: `func probe() any { return http.DefaultTransport.(*http.Transport).Clone() }`, path: "pkg/httpclient/transport.go"},
		{code: `func probe(c *http.Client) any {
			r, _ := gethrpc.DialOptions(context.Background(), "http://node", gethrpc.WithHTTPClient(c))
			return ethclient.NewClient(r)
		}`},
		{code: `func probe(c *http.Client) any {
			return solanarpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts("http://node", &jsonrpc.RPCClientOpts{HTTPClient: c}))
		}`},
		{code: `func probe(c *http.Client) any { cfg, _ := xrplrpc.NewClientConfig("http://node", xrplrpc.WithHTTPClient(c)); return cfg }`},
		{code: `func probe() any { c, _ := grpcclient.NewClient("node:50051"); return c }`},
		{code: `func probe() any { c, _ := grpc.NewClient("node:50051"); return c }`, path: "pkg/grpcclient/keepalive.go"},
		{code: `func probe() any { http := struct{ DefaultClient int }{}; return http.DefaultClient }`},
	} {
		path := tc.path
		if path == "" {
			path = "internal/probe/probe.go"
		}
		bypasses, _, err := outboundBypasses(path, []byte(header+tc.code))
		if err != nil {
			t.Fatalf("parse %q: %v", tc.code, err)
		}
		if refused := len(bypasses) > 0; refused != tc.refused {
			t.Errorf("%s in %s: refused %v, want %v %v", tc.code, path, refused, tc.refused, bypasses)
		}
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
