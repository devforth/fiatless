package tronscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// A 256 MiB transactions page needs some 8.5 MB/s to arrive in a fixed 30 s: one still arriving is read, and one
// that stops arriving is stopped by name.
func TestAPageThatKeepsArrivingIsReadAndOneThatStallsIsStopped(t *testing.T) {
	const stall = 200 * time.Millisecond
	serve := func(gap time.Duration) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"total":10,"rangeTotal":10,"data":[`)
			for index := range 10 {
				if index > 0 {
					_, _ = fmt.Fprint(w, ",")
				}
				_, _ = fmt.Fprintf(w, `{"block":%d,"timestamp":1700000000000}`, 900+index)
				w.(http.Flusher).Flush()
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = fmt.Fprint(w, `]}`)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}

	page, err := newClient(serve(stall/4), "", 0, nil, stall).ListTransactions(context.Background(), "Tw", 0, 0, 0, 10)
	if err != nil || len(page.Rows) != 10 {
		t.Fatalf("a page arriving for longer than the stall time = %d rows, %v", len(page.Rows), err)
	}
	_, err = newClient(serve(time.Hour), "", 0, nil, stall).ListTransactions(context.Background(), "Tw", 0, 0, 0, 10)
	if !errors.Is(err, httpclient.ErrStalled) {
		t.Fatalf("a page that stopped arriving = %v, want it stopped by name", err)
	}
}
