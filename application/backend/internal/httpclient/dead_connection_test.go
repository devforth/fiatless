package httpclient

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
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
	netHTTPUtil   = "net/http/httputil"
	gethRPC       = "github.com/ethereum/go-ethereum/rpc"
	solanaJSONRPC = "github.com/gagliardetto/solana-go/rpc/jsonrpc"
	xrplRPC       = "github.com/Peersyst/xrpl-go/xrpl/rpc"
	grpcGo        = "google.golang.org/grpc"
	checkedHTTP   = "github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Each goes around the checked clients; any reference is refused, so a function value is too.
var ownClient = map[string][]string{
	netHTTP: {"Get", "Head", "Post", "PostForm"},
	"github.com/ethereum/go-ethereum/ethclient": {"Dial", "DialContext"},
	gethRPC: {"Dial", "DialContext", "DialHTTP", "DialWebsocket", "DialWebsocketWithDialer", "DialIPC"},
	"github.com/gagliardetto/solana-go/rpc": {"New", "NewWithHeaders", "NewWithCommitment", "NewWithTimeout",
		"NewWithTimeoutAndCommitment"},
	solanaJSONRPC: {"NewClient"},
	"github.com/gagliardetto/solana-go/rpc/ws":   {"Connect", "ConnectWithOptions"},
	"github.com/Peersyst/xrpl-go/xrpl/websocket": {"NewClient"},
	netHTTPUtil:  {"NewSingleHostReverseProxy"},
	"net":        {"Dial", "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix"},
	"crypto/tls": {"Dial", "DialWithDialer"},
	// Only internal/grpcclient/keepalive.go dials, and nothing may override its keepalive.
	grpcGo: {"NewClient", "Dial", "DialContext", "WithKeepaliveParams"},
}

// Each dials on a client of its own, and nothing in the product imports it.
var ownClientPackages = []string{"github.com/gorilla/websocket", "net/rpc", "net/rpc/jsonrpc",
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"}

// Each dials on a client of its own unless handed one through this option.
var clientOption = map[string]map[string]string{
	gethRPC: {"DialOptions": "WithHTTPClient"},
	xrplRPC: {"NewClientConfig": "WithHTTPClient"},
}

// A literal of each whose field is nil gets its package's default client.
var clientField = map[string]map[string]string{
	netHTTP:       {"Client": "Transport"},
	netHTTPUtil:   {"ReverseProxy": "Transport"},
	solanaJSONRPC: {"RPCClientOpts": "HTTPClient"},
}

// Outside internal/httpclient a value of each dials without the health check; a pointer type or a checked literal is
// none.
var clientType = map[string][]string{
	netHTTP:                  {"Client", "Transport"},
	netHTTPUtil:              {"ReverseProxy"},
	solanaJSONRPC:            {"RPCClientOpts"},
	"golang.org/x/net/http2": {"Transport"},
	"net":                    {"Dialer"},
	"crypto/tls":             {"Dialer"},
}

// Setting one outside internal/httpclient can take the health check off a checked client or transport.
var clientSettings = []string{"Transport", "HTTP2", "Protocols", "TLSNextProto", "ForceAttemptHTTP2", "HTTPClient"}

// Test support, which the binary never links.
var testSupport = []string{"internal/testutil/", "internal/mainnetcorpus/"}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// Reports, by line, each client the file builds around internal/httpclient and internal/grpcclient; test support is
// skipped.
func outboundBypasses(path string, source []byte) ([]string, bool, error) {
	if slices.ContainsFunc(testSupport, func(dir string) bool { return strings.HasPrefix(path, dir) }) {
		return nil, true, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, source, 0)
	if err != nil {
		return nil, false, err
	}
	var bypasses []string
	refuse := func(node ast.Node, format string, args ...any) {
		bypasses = append(bypasses, fmt.Sprintf("%s:%d: %s", path, fset.Position(node.Pos()).Line, fmt.Sprintf(format, args...)))
	}
	checkedPackage := strings.HasPrefix(path, "internal/httpclient/")
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		name := importPath[strings.LastIndex(importPath, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		_, dials := ownClient[importPath]
		_, builds := clientType[importPath]
		switch {
		case slices.Contains(ownClientPackages, importPath):
			refuse(spec, "%s dials on a client of its own", importPath)
		case name == "." && (dials || builds || clientOption[importPath] != nil):
			refuse(spec, "a dot import of %s hides its clients from this guard", importPath)
		}
	}
	// The file alone, against empty packages of its imports' last names: enough to resolve its own names.
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	stand := map[string]*types.Package{}
	config := types.Config{
		Importer: importerFunc(func(importPath string) (*types.Package, error) {
			if stand[importPath] == nil {
				stand[importPath] = types.NewPackage(importPath, importPath[strings.LastIndex(importPath, "/")+1:])
				stand[importPath].MarkComplete()
			}
			return stand[importPath], nil
		}),
		Error: func(error) {}, // the empty packages declare nothing, and the file's other files are not read
	}
	_, _ = config.Check(file.Name.Name, fset, []*ast.File{file}, info)
	// A local variable named like a package resolves to the variable, so it is not taken for the package.
	qualified := func(expr ast.Expr) (string, string) {
		if selector, ok := expr.(*ast.SelectorExpr); ok {
			if ident, ok := selector.X.(*ast.Ident); ok {
				if name, ok := info.Uses[ident].(*types.PkgName); ok {
					return name.Imported().Path(), selector.Sel.Name
				}
			}
		}
		return "", ""
	}
	// What a local name was declared with; a parameter or a bare var has nothing.
	values := map[token.Pos]ast.Expr{}
	ast.Inspect(file, func(node ast.Node) bool {
		switch decl := node.(type) {
		case *ast.AssignStmt:
			for i, target := range decl.Lhs {
				if name, ok := target.(*ast.Ident); ok && decl.Tok == token.DEFINE && len(decl.Rhs) == len(decl.Lhs) {
					values[name.Pos()] = decl.Rhs[i]
				}
			}
		case *ast.ValueSpec:
			for i, name := range decl.Names {
				if len(decl.Values) == len(decl.Names) {
					values[name.Pos()] = decl.Values[i]
				}
			}
		}
		return true
	})
	declaredWith := func(ident *ast.Ident) ast.Expr {
		if variable, ok := info.Uses[ident].(*types.Var); ok {
			return values[variable.Pos()]
		}
		return nil
	}
	// A transport or client handed over must be built here from internal/httpclient: any other may be nil, which falls
	// back to its package's default. A literal of a clientField type is checked on its own.
	var checked func(ast.Expr) bool
	checked = func(expr ast.Expr) bool {
		switch expr := ast.Unparen(expr).(type) {
		case *ast.CallExpr:
			pkg, _ := qualified(expr.Fun)
			return pkg == checkedHTTP
		case *ast.SelectorExpr:
			pkg, _ := qualified(expr)
			return pkg == checkedHTTP
		case *ast.UnaryExpr:
			return expr.Op == token.AND && checked(expr.X)
		case *ast.CompositeLit:
			pkg, name := qualified(expr.Type)
			// Or a wrapper type of the file's own around a checked transport.
			_, wrapper := expr.Type.(*ast.Ident)
			// Or a internal/httpclient wrapper whose Base, when set, is checked: unset, it dials on the shared transport.
			uncheckedBase := slices.ContainsFunc(expr.Elts, func(element ast.Expr) bool {
				pair, ok := element.(*ast.KeyValueExpr)
				if !ok {
					return false
				}
				key, named := pair.Key.(*ast.Ident)
				return named && key.Name == "Base" && !checked(pair.Value)
			})
			return clientField[pkg][name] != "" || pkg == checkedHTTP && !uncheckedBase ||
				wrapper && slices.ContainsFunc(expr.Elts, func(element ast.Expr) bool {
					pair, ok := element.(*ast.KeyValueExpr)
					return ok && checked(pair.Value)
				})
		case *ast.Ident:
			value := declaredWith(expr)
			return value != nil && checked(value)
		}
		return false
	}
	var ancestors []ast.Node
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			ancestors = ancestors[:len(ancestors)-1]
			return true
		}
		ancestors = append(ancestors, node)
		ancestor := func(n int) ast.Node {
			if n >= len(ancestors) {
				return nil
			}
			return ancestors[len(ancestors)-1-n]
		}
		switch node := node.(type) {
		case *ast.CompositeLit:
			pkg, name := qualified(node.Type)
			field, watched := clientField[pkg][name]
			if watched && !slices.ContainsFunc(node.Elts, func(element ast.Expr) bool {
				pair, ok := element.(*ast.KeyValueExpr)
				if !ok {
					return false
				}
				key, ok := pair.Key.(*ast.Ident)
				return ok && key.Name == field && checked(pair.Value)
			}) {
				refuse(node, "a %s literal needs its %s built here from internal/httpclient; a nil one gets its package's default client",
					name, field)
			}
		case *ast.CallExpr:
			pkg, name := qualified(node.Fun)
			switch {
			case clientOption[pkg][name] != "" && !slices.ContainsFunc(node.Args, func(argument ast.Expr) bool {
				call, ok := argument.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					return false
				}
				optionPkg, option := qualified(call.Fun)
				return optionPkg == pkg && option == clientOption[pkg][name] && checked(call.Args[0])
			}):
				refuse(node, "%s.%s needs %s with a client built here from internal/httpclient, or it dials on its own", pkg, name,
					clientOption[pkg][name])
			case pkg == solanaJSONRPC && name == "NewClientWithOpts" && (len(node.Args) != 2 || !checked(node.Args[1])):
				refuse(node, "%s.%s needs options built here, or it dials on a client of its own", pkg, name)
			}
		case *ast.SelectorExpr:
			pkg, name := qualified(node)
			call, called := ancestor(1).(*ast.CallExpr)
			switch {
			case slices.Contains(ownClient[pkg], name) && !(pkg == grpcGo && path == "internal/grpcclient/keepalive.go"):
				refuse(node, "%s.%s goes around the checked clients of internal/httpclient and internal/grpcclient", pkg, name)
			case (clientOption[pkg][name] != "" || pkg == solanaJSONRPC && name == "NewClientWithOpts") &&
				!(called && call.Fun == node):
				refuse(node, "%s.%s as a value escapes the check of the client it is handed", pkg, name)
			case pkg == netHTTP && name == "DefaultClient":
				refuse(node, "http.DefaultClient dials on http.DefaultTransport")
			case pkg == netHTTP && name == "DefaultTransport" && path != "internal/httpclient/transport.go":
				refuse(node, "http.DefaultTransport has no health check")
			case slices.Contains(clientType[pkg], name) && !checkedPackage:
				// A pointer type is no value unless something is converted to it.
				if _, pointer := ancestor(1).(*ast.StarExpr); pointer {
					paren, parenthesized := ancestor(2).(*ast.ParenExpr)
					conversion, converted := ancestor(3).(*ast.CallExpr)
					if !parenthesized || !converted || conversion.Fun != paren {
						break
					}
				}
				if literal, ok := ancestor(1).(*ast.CompositeLit); ok && literal.Type == node && clientField[pkg][name] != "" {
					break
				}
				refuse(node, "a %s.%s value outside internal/httpclient dials without the health check", pkg, name)
			}
		case *ast.AssignStmt:
			if checkedPackage {
				break
			}
			for _, target := range node.Lhs {
				ast.Inspect(target, func(part ast.Node) bool {
					if selector, ok := part.(*ast.SelectorExpr); ok && slices.Contains(clientSettings, selector.Sel.Name) {
						refuse(selector, "setting %s outside internal/httpclient can take the health check off a checked client",
							selector.Sel.Name)
					}
					return true
				})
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
	"crypto/tls"
	"net"
	"net/http"
	nethttp "net/http"
	"net/http/httputil"
	"net/url"
	"reflect"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/grpcclient"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	xrplrpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
	xrplws "github.com/Peersyst/xrpl-go/xrpl/websocket"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/gagliardetto/solana-go/rpc/ws"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

`
	// A source replaces the header and the code.
	for _, tc := range []struct {
		code, source, path string
		refused            bool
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
		// Function values.
		{code: `func probe() any { get := http.Get; r, _ := get("http://node"); return r }`, refused: true},
		{code: `func probe() any { dial := ethclient.Dial; c, _ := dial("http://node"); return c }`, refused: true},
		{code: `func probe() any { newClient := grpc.NewClient; c, _ := newClient("node:50051"); return c }`, refused: true},
		{code: `func probe() any {
			dial := gethrpc.DialOptions
			r, _ := dial(context.Background(), "http://node", gethrpc.WithHTTPClient(&http.Client{Transport: httpclient.DefaultTransport}))
			return r
		}`, refused: true},
		{code: `func probe() any {
			newClient := jsonrpc.NewClientWithOpts
			return newClient("http://node", &jsonrpc.RPCClientOpts{HTTPClient: &http.Client{Transport: httpclient.DefaultTransport}})
		}`, refused: true},
		// A transport or client that is or may be nil.
		{code: `func probe() any { return &http.Client{Transport: http.RoundTripper(nil)} }`, refused: true},
		{code: `func probe() any { var rt http.RoundTripper; return &http.Client{Transport: rt} }`, refused: true},
		{code: `func probe(base http.RoundTripper) any { return &http.Client{Transport: base} }`, refused: true},
		{code: `func probe(o struct{ rt http.RoundTripper }) any { return &http.Client{Transport: o.rt} }`, refused: true},
		{code: `type wrapper struct{ next http.RoundTripper }
		func probe() any { return &http.Client{Transport: &wrapper{next: nil}} }`, refused: true},
		{code: `func probe() any { c, _ := gethrpc.DialOptions(context.Background(), "http://node", gethrpc.WithHTTPClient(nil)); return c }`,
			refused: true},
		{code: `func probe(c *http.Client) any {
			r, _ := gethrpc.DialOptions(context.Background(), "http://node", gethrpc.WithHTTPClient(c))
			return r
		}`, refused: true},
		{code: `func probe() any { c, _ := xrplrpc.NewClientConfig("http://node", xrplrpc.WithHTTPClient(nil)); return c }`, refused: true},
		{code: `func probe() any {
			var hc *http.Client
			return jsonrpc.NewClientWithOpts("http://node", &jsonrpc.RPCClientOpts{HTTPClient: hc})
		}`, refused: true},
		{code: `func probe() any { return jsonrpc.NewClientWithOpts("http://node", new(jsonrpc.RPCClientOpts)) }`, refused: true},
		{code: `func probe() any { var o jsonrpc.RPCClientOpts; return &o }`, refused: true},
		{code: `func probe() any { return reflect.New(reflect.TypeOf((*http.Client)(nil)).Elem()).Interface() }`, refused: true},
		// Settings that take the health check off a checked client.
		{code: `func probe() any { c := &http.Client{Transport: httpclient.NewTransport()}; c.Transport = nil; return c }`, refused: true},
		{code: `func probe() any { t := httpclient.NewTransport(); t.HTTP2 = nil; return &http.Client{Transport: t} }`, refused: true},
		{code: `func probe(t *http.Transport) { t.HTTP2.SendPingTimeout = 0 }`, refused: true},
		{code: `func probe(t *http.Transport) { t.Protocols = new(http.Protocols) }`, refused: true},
		{code: `func probe(t *http.Transport) { t.TLSNextProto = nil }`, refused: true},
		{code: `func probe(t *http.Transport) { t.ForceAttemptHTTP2 = false }`, refused: true},
		{code: `func probe(o *jsonrpc.RPCClientOpts) { o.HTTPClient = nil }`, refused: true},
		{code: `func probe() any {
			c, _ := grpcclient.NewClient("node:50051", grpc.WithKeepaliveParams(keepalive.ClientParameters{}))
			return c
		}`, refused: true},
		{code: `func probe() any { c, _ := grpc.NewClient("node:50051"); return c }`, path: "internal/grpcclient/raw.go", refused: true},
		// Other clients and raw sockets.
		{code: `func probe() any { c, _ := net.Dial("tcp", "node:8545"); return c }`, refused: true},
		{code: `func probe() any { c, _ := (&net.Dialer{}).Dial("tcp", "node:8545"); return c }`, refused: true},
		{code: `func probe() any { c, _ := tls.Dial("tcp", "node:443", nil); return c }`, refused: true},
		{code: `func probe() any { u, _ := url.Parse("http://node"); return httputil.NewSingleHostReverseProxy(u) }`, refused: true},
		{code: `func probe() any { return &httputil.ReverseProxy{} }`, refused: true},
		{source: "package probe\n\nimport . \"net/http\"\n\nfunc probe() any { return &Client{} }", refused: true},
		{source: "package probe\n\nimport \"github.com/gorilla/websocket\"\n\nvar dialer = websocket.DefaultDialer", refused: true},
		{source: "package probe\n\nimport \"net/rpc/jsonrpc\"\n\nvar dial = jsonrpc.Dial", refused: true},
		{source: "package probe\n\nimport \"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp\"\n\n" +
			"var transport = otelhttp.NewTransport(nil)", refused: true},
		{source: "package probe\n\nimport (\n\t\"net/http\"\n\t_ \"testing\"\n)\n\nvar client = &http.Client{}", refused: true},

		{code: `func probe() any { return &http.Client{Transport: httpclient.DefaultTransport} }`},
		{code: `func probe(r *http.Request) any { w, _ := (&http.Client{Transport: httpclient.NewTransport()}).Do(r); return w }`},
		{code: `func probe(c *http.Client) *http.Client { var t *http.Transport; _ = t; return c }`},
		{code: `func probe() any { return http.DefaultTransport.(*http.Transport).Clone() }`, path: "internal/httpclient/transport.go"},
		{code: `func probe() any {
			c := &http.Client{Transport: httpclient.DefaultTransport}
			r, _ := gethrpc.DialOptions(context.Background(), "http://node", gethrpc.WithHTTPClient(c))
			return ethclient.NewClient(r)
		}`},
		{code: `func probe() any {
			c := &http.Client{Transport: httpclient.NewTransport()}
			return solanarpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts("http://node", &jsonrpc.RPCClientOpts{HTTPClient: c}))
		}`},
		{code: `func probe() any {
			c := &http.Client{Transport: httpclient.NewRateLimitedTransport(1, nil)}
			cfg, _ := xrplrpc.NewClientConfig("http://node", xrplrpc.WithHTTPClient(c))
			return cfg
		}`},
		{code: `func probe() any { t := httpclient.NewTransport(); t.IdleConnTimeout = time.Second; return &http.Client{Transport: t} }`},
		{code: `func probe() any { return &httputil.ReverseProxy{Transport: httpclient.DefaultTransport} }`},
		{code: `type wrapper struct{ next http.RoundTripper }
		var _ http.RoundTripper = (*wrapper)(nil)
		func probe() any {
			rt := httpclient.NewRateLimitedTransport(1, httpclient.NewRestrictedTransport(false))
			return &http.Client{Transport: &wrapper{next: rt}}
		}`},
		{code: `func probe() any {
			t := httpclient.NewTransport()
			return &http.Client{Transport: httpclient.StallTransport{Base: t, Idle: time.Second}}
		}`},
		{code: `func probe() any { return &http.Client{Transport: httpclient.StallTransport{Idle: time.Second}} }`},
		{code: `func probe(base http.RoundTripper) any {
			return &http.Client{Transport: httpclient.StallTransport{Base: base, Idle: time.Second}}
		}`, refused: true},
		{code: `func probe() any { c, _ := grpcclient.NewClient("node:50051"); return c }`},
		{code: `func probe() any {
			c, _ := grpc.NewClient("node:50051", grpc.WithKeepaliveParams(keepalive.ClientParameters{}))
			return c
		}`, path: "internal/grpcclient/keepalive.go"},
		{code: `func probe() any { http := struct{ DefaultClient int }{}; return http.DefaultClient }`},
		{code: `func probe() any { t := http.DefaultTransport.(*http.Transport).Clone(); t.HTTP2 = nil; return &net.Dialer{} }`,
			path: "internal/httpclient/transport.go"},
		{source: "package testutil\n\nimport (\n\t\"net/http\"\n\t_ \"testing\"\n)\n\nvar client = &http.Client{}",
			path: "internal/testutil/probe.go"},
	} {
		path := tc.path
		if path == "" {
			path = "internal/probe/probe.go"
		}
		source := tc.source
		if source == "" {
			source = header + tc.code
		}
		bypasses, _, err := outboundBypasses(path, []byte(source))
		if err != nil {
			t.Fatalf("parse %q: %v", source, err)
		}
		if refused := len(bypasses) > 0; refused != tc.refused {
			t.Errorf("%s%s in %s: refused %v, want %v %v", tc.code, tc.source, path, refused, tc.refused, bypasses)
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
