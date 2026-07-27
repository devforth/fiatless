package etherscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

const coverageBlockHash = "0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func TestGetBlockByNumberUsesExactHistoricalBoundary(t *testing.T) {
	client, captured := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","hash":%q,"transactions":[]}}`, coverageBlockHash)
	})
	block, err := client.GetBlockByNumber(context.Background(), 8453, 100)
	if err != nil {
		t.Fatalf("get block: %v", err)
	}
	if block.Number != "0x64" || block.Hash != coverageBlockHash {
		t.Fatalf("block = %+v", block)
	}
	want := map[string]string{
		"chainid": "8453", "module": "proxy", "action": "eth_getBlockByNumber",
		"tag": "0x64", "boolean": "false", "apikey": "test-key",
	}
	for key, value := range want {
		if got := captured.Get(key); got != value {
			t.Errorf("query %s = %q, want %q", key, got, value)
		}
	}
	if captured.Has("txhash") {
		t.Fatalf("boundary query included transaction identity: %v", captured)
	}
}

func TestGetBlockByNumberFailsClosedForUnverifiableProvider(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{
			name: "unsupported chain",
			body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Missing or unsupported chainid"}}`,
			want: ErrUnsupportedChain,
		},
		{
			name: "null block",
			body: `{"jsonrpc":"2.0","id":1,"result":null}`,
			want: ErrProxyResultNotFound,
		},
		{
			name: "missing identity",
			body: `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64"}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, test.body)
			})
			_, err := client.GetBlockByNumber(context.Background(), 1, 100)
			if err == nil {
				t.Fatal("unverifiable provider response was accepted")
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestGetBlockByNumberRejectsInvalidRequestBeforeHTTP(t *testing.T) {
	var calls atomic.Int64
	client, _ := newTestClient(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	for _, request := range []struct {
		chainID int64
		block   int64
	}{{chainID: 0, block: 1}, {chainID: 1, block: -1}} {
		if _, err := client.GetBlockByNumber(context.Background(), request.chainID, request.block); err == nil {
			t.Fatalf("invalid request %+v was accepted", request)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests made %d HTTP calls", calls.Load())
	}
}
