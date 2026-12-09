package bitcoin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// Kilobytes for a block hash were cut and compared as a hash, a wrong network by misdiagnosis; now named, as is a
// page longer than Esplora's 25 rows.
func TestAnIndexAnswerPastItsCeilingFailsTheWalletByName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/txs/chain") {
			_, _ = w.Write([]byte("[" + strings.TrimSuffix(strings.Repeat(`{"status":{}},`, 26), ",") + "]"))
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("0", 2<<20)))
	}))
	defer server.Close()
	discovery, err := NewEsploraDiscovery(server.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, hashErr := discovery.BlockHashAt(context.Background(), 100)
	_, countErr := discovery.ConfirmedCount(context.Background(), walletAddress)
	_, tipErr := discovery.TipHeight(context.Background())
	_, pageErr := discovery.Transactions(context.Background(), walletAddress, "")
	for name, err := range map[string]error{"block hash": hashErr, "address stats": countErr, "tip": tipErr,
		"26 rows": pageErr} {
		var safe *historybackfill.SafeError
		classified := historybackfill.Classify(context.Background(), "history_bitcoin", err, sentinels...)
		if !errors.As(classified, &safe) || safe.Retryable || safe.Code != "history_bitcoin_response_too_large" {
			t.Errorf("%s past its ceiling = %v, want a permanent history_bitcoin_response_too_large", name, classified)
		}
	}
}
