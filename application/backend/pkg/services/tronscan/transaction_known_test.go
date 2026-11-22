package tronscan

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"fiatless/pkg/httpclient"
)

const knownTxID = "7be3bd1a1ebc44a9439d07198b449b9dcdf1512ba20a3b26fbc78b80977c0f01"

// As mainnet answered on 2026-11-22: the transaction for its id in lower case, {} for an unknown id and for a known
// one in upper case, 400 for no id at all.
func tronscanTransactionInfo(w http.ResponseWriter, r *http.Request) {
	switch hash := r.URL.Query().Get("hash"); {
	case r.URL.Path != transactionInfoPath:
		http.NotFound(w, r)
	case hash == knownTxID:
		_, _ = w.Write([]byte(`{"block":88214570,"hash":"` + knownTxID + `","confirmed":false,"contractRet":"SUCCESS"}`))
	case len(hash) == 64:
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"hash must be a 64-character hex transaction hash"}`))
	}
}

func TestTransactionKnownAsksInTronsSpelling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(tronscanTransactionInfo))
	defer server.Close()
	client := NewClient(server.URL, "", 0, nil)
	for txID, want := range map[string]bool{
		knownTxID: true, strings.ToUpper(knownTxID): true, "0x" + knownTxID: true,
		strings.Repeat("ab", 32): false,
	} {
		known, err := client.TransactionKnown(context.Background(), txID)
		if err != nil || known != want {
			t.Fatalf("%s: known = %v (err %v), want %v", txID, known, err, want)
		}
	}
}

// Only {} says unknown: a null, an error at 200, another transaction, a status or a malformed id is no answer.
func TestTransactionKnownReadsOnlyAnEmptyObjectAsUnknown(t *testing.T) {
	for body, status := range map[string]int{
		`null`: http.StatusOK, `{"message":"busy"}`: http.StatusOK,
		`{"hash":"` + strings.Repeat("cd", 32) + `"}`: http.StatusOK, `{}`: http.StatusTooManyRequests,
		`not json`: http.StatusOK,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		known, err := NewClient(server.URL, "", 0, nil).TransactionKnown(context.Background(), knownTxID)
		server.Close()
		if err == nil || known {
			t.Fatalf("%d %s: known = %v (err %v), want no answer", status, body, known, err)
		}
		if status == http.StatusTooManyRequests && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("a 429 = %v, want ErrRateLimited", err)
		}
	}
	if _, err := NewClient("http://127.0.0.1:1", "", 0, nil).TransactionKnown(context.Background(), "abc"); err == nil {
		t.Fatal("a malformed id was asked")
	}
}

// One limiter serves both: history reads take it one at a time behind a payout's lookups (httpclient.AwaitToken).
func TestHistoryReadsWaitBehindAPayoutsLookups(t *testing.T) {
	var mu sync.Mutex
	background := map[string]bool{}
	recorder := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		background[r.URL.Path] = httpclient.IsBackground(r.Context())
		mu.Unlock()
		recorded := httptest.NewRecorder()
		_, _ = recorded.WriteString(`{"total":0,"data":[],"token_transfers":[]}`)
		return recorded.Result(), nil
	})
	client := NewClient("https://tronscan.test", "", 1000, recorder)
	ctx := context.Background()
	_, _ = client.ListTransactions(ctx, "Tw", 0, 0, 0, 10)
	_, _ = client.ListTRXTransfers(ctx, "Tw", 0, 0, 0, 10)
	_, _ = client.ListTRC20Transfers(ctx, "Tw", "Tc", 0, 0, 0, 10)
	_, _ = client.LatestBlock(ctx)
	_, _ = client.TransactionKnown(ctx, knownTxID)
	want := map[string]bool{
		transactionsPath: true, "/api/transfer/trx": true, "/api/token_trc20/transfers": true,
		"/api/block": false, transactionInfoPath: false,
	}
	for path, wantBackground := range want {
		if got, asked := background[path]; !asked || got != wantBackground {
			t.Fatalf("%s asked %v as background %v, want background %v", path, asked, got, wantBackground)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
