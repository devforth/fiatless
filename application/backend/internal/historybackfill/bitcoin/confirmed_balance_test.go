package bitcoin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The confirmed sums only, and never a missing one read as zero: that would invent a balance or hide one.
func TestEsploraConfirmedBalanceIsFundedLessSpent(t *testing.T) {
	for body, want := range map[string]string{
		`{"chain_stats":{"tx_count":3,"funded_txo_sum":5000,"spent_txo_sum":1200},"mempool_stats":{"funded_txo_sum":99}}`: "3800",
		`{"chain_stats":{"tx_count":3,"funded_txo_sum":5000}}`:                                                            "no confirmed balance",
		`{"chain_stats":{"tx_count":3,"spent_txo_sum":0}}`:                                                                "no confirmed balance",
		`{"chain_stats":{"tx_count":3,"funded_txo_sum":1000,"spent_txo_sum":1200}}`:                                       "no confirmed balance",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/address/"+walletAddress {
				http.NotFound(w, request)
				return
			}
			_, _ = fmt.Fprint(w, body)
		}))
		discovery, err := NewEsploraDiscovery(server.URL, 0)
		if err != nil {
			t.Fatal(err)
		}
		sats, err := discovery.ConfirmedBalance(context.Background(), walletAddress)
		server.Close()
		got := fmt.Sprint(sats)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, want) || (err == nil) != (want == "3800") {
			t.Fatalf("%s: balance = %q, want %q", body, got, want)
		}
	}
}
