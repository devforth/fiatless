package etherscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *url.Values) {
	t.Helper()
	var captured url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.URL.Query()
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return NewClient(server.URL, "test-key", 0, nil), &captured
}

func ok(rows string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"1","message":"OK","result":%s}`, rows)
	}
}

func notOK(message, result string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"0","message":%q,"result":%q}`, message, result)
	}
}

func TestListSendsV2Parameters(t *testing.T) {
	client, captured := newTestClient(t, ok(`[]`))

	if _, err := client.ListTokenTransfers(context.Background(), 8453, "0xabc", "0xdef", 100, 200, 2, 50); err != nil {
		t.Fatalf("list: %v", err)
	}

	want := map[string]string{
		"chainid":         "8453",
		"module":          "account",
		"action":          "tokentx",
		"address":         "0xabc",
		"contractaddress": "0xdef",
		"startblock":      "100",
		"endblock":        "200",
		"page":            "2",
		"offset":          "50",
		"sort":            "asc",
		"apikey":          "test-key",
	}
	for k, v := range want {
		if got := captured.Get(k); got != v {
			t.Errorf("query %s = %q, want %q", k, got, v)
		}
	}
}

func TestListOmitsPaginationWhenUnset(t *testing.T) {
	client, captured := newTestClient(t, ok(`[]`))
	if _, err := client.ListInternalTransactionsByBlockRange(context.Background(), 1, 5, 10, 0, 0); err != nil {
		t.Fatalf("list: %v", err)
	}
	if captured.Has("page") || captured.Has("offset") || captured.Has("address") {
		t.Fatalf("block-range mode must omit page/offset/address, got %v", captured)
	}
	if captured.Get("action") != "txlistinternal" {
		t.Fatalf("action = %q", captured.Get("action"))
	}
}

func TestListDecodesRows(t *testing.T) {
	client, _ := newTestClient(t, ok(`[{"blockNumber":"7","hash":"0xh","from":"0xf","to":"0xt","value":"42","timeStamp":"1700000000"}]`))
	rows, err := client.ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].Hash != "0xh" || rows[0].Value != "42" || rows[0].BlockNumber != "7" {
		t.Fatalf("unexpected rows %+v", rows)
	}
}

func TestNoTransactionsFoundIsEmpty(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"0","message":"No transactions found","result":[]}`)
	})
	rows, err := client.ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, 100)
	if err != nil {
		t.Fatalf("no-transactions must not error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("want empty, got %d", len(rows))
	}
}

func TestTypedErrors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    error
	}{
		{"rate limit", notOK("NOTOK", "Max calls per sec rate limit reached (5/sec)"), ErrRateLimited},
		{"invalid key", notOK("NOTOK", "Invalid API Key"), ErrInvalidAPIKey},
		{"unsupported chain", notOK("NOTOK", "Missing or unsupported chainid parameter (required for v2 api)"), ErrUnsupportedChain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newTestClient(t, tc.handler)
			_, err := client.ListNormalTransactions(context.Background(), 999, "0xabc", 0, 10, 1, 100)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			// The API key must never leak through error text.
			if err != nil && strings.Contains(err.Error(), "test-key") {
				t.Fatalf("error leaks api key: %q", err)
			}
		})
	}
}

func TestMalformedResponse(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"1","message":"OK","result":"not-an-array"}`)
	})
	if _, err := client.ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, 100); err == nil {
		t.Fatal("malformed result must error")
	}
}

func TestHTTPError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := client.ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, 100); err == nil {
		t.Fatal("HTTP 502 must error")
	}
}
