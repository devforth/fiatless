package httpclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	bypass := regexp.MustCompile(`\bhttp\.(DefaultTransport|DefaultClient|Get\(|Head\(|Post\(|PostForm\()|\bhttp\.Transport\{`)
	dial := regexp.MustCompile(`\bgrpc\.(NewClient|Dial|DialContext)\(`)
	scanned := 0
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		slashed := filepath.ToSlash(path)
		if !strings.HasSuffix(slashed, ".go") || strings.HasSuffix(slashed, "_test.go") ||
			strings.HasSuffix(slashed, "/pkg/httpclient/transport.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Test support, never in the app.
		if bytes.Contains(source, []byte(`"testing"`)) {
			return nil
		}
		scanned++
		if bypass.Match(source) {
			t.Errorf("%s builds an HTTP client on a transport outside pkg/httpclient", slashed)
		}
		if dials := len(dial.FindAll(source, -1)); dials != bytes.Count(source, []byte("grpcclient.Keepalive")) {
			t.Errorf("%s dials gRPC %d times without grpcclient.Keepalive on each", slashed, dials)
		}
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
