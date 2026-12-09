package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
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

// Every EVM lane (live scanner, history, payouts, sweeps, custody readers) reads its node through this client.
func TestAnEVMNodeConnectionThatStopsAnsweringIsReplacedWithinTheBound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		overTLS    bool
		protoMajor int64
	}{
		{"HTTP/2 over TLS", true, 2},
		{"HTTP/1.1 in plain text", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var protoMajor atomic.Int64
			node := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				protoMajor.Store(int64(r.ProtoMajor))
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
			}))
			scheme := "http"
			if tc.overTLS {
				node.EnableHTTP2 = true
				node.StartTLS()
				scheme = "https"
			} else {
				node.Start()
			}
			t.Cleanup(node.Close)
			proxy := testutil.NewBlackhole(t, node.Listener.Addr().String())
			client, err := NewRestrictedEthereumClient(scheme+"://"+proxy.Addr, 0, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)

			proxy.RequireRecovery(t, 2*time.Second, func(ctx context.Context) error {
				_, err := client.BlockNumber(ctx)
				return err
			})
			if protoMajor.Load() != tc.protoMajor {
				t.Fatalf("the node was asked over HTTP/%d, want HTTP/%d", protoMajor.Load(), tc.protoMajor)
			}
		})
	}
}
