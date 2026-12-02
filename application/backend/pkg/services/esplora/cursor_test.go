package esplora

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The next page starts below the txid Esplora named, sent as Esplora spells it: any other spelling names no transaction.
func TestThePageCursorIsTheTxidEsploraNamed(t *testing.T) {
	cursor := strings.Repeat("ab", 32)
	asked := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.Path
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(server.Close)
	if _, err := NewClient(server.URL, 0, nil).ListAddressTransactions(context.Background(), "bc1qwallet",
		cursor); err != nil {
		t.Fatal(err)
	}
	if got, want := <-asked, "/address/bc1qwallet/txs/chain/"+cursor; got != want {
		t.Fatalf("asked %s, want %s", got, want)
	}
}
