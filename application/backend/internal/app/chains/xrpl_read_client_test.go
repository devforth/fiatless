package chains

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// A protocol-maximum ledger answers in some 1.9 GB, 63 MB/s over a fixed 30 s: the scanner's and the history
// lane's reads run while they receive, to their lease or attempt, and stop only when nothing arrives.
func TestXRPLLedgerReadsRunWhileTheyReceiveAndStopWhenTheyStall(t *testing.T) {
	const stall = 200 * time.Millisecond
	serve := func(gap time.Duration) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for range 10 {
				_, _ = w.Write([]byte(`{"ledger":1}`))
				w.(http.Flusher).Flush()
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	read := func(url string) error {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := xrplReadClient(0, stall).Do(request)
		if err != nil {
			return err
		}
		defer func() { _ = response.Body.Close() }()
		_, err = io.ReadAll(response.Body)
		return err
	}

	if err := read(serve(stall / 4)); err != nil {
		t.Fatalf("a ledger arriving for longer than the stall time, never that long apart = %v", err)
	}
	if err := read(serve(time.Hour)); !errors.Is(err, httpclient.ErrStalled) {
		t.Fatalf("a ledger that stopped arriving = %v, want it stopped by name", err)
	}
}
