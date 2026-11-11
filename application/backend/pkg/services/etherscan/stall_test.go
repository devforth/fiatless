package etherscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fiatless/pkg/httpclient"
)

// A page of rows carrying call data runs to 32 MiB, past a fixed 30 s on a slow link: one still arriving is read,
// and one that stops arriving is stopped by name.
func TestAPageThatKeepsArrivingIsReadAndOneThatStallsIsStopped(t *testing.T) {
	const stall = 200 * time.Millisecond
	serve := func(gap time.Duration) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"status":"1","message":"OK","result":[`)
			for index := range 10 {
				if index > 0 {
					_, _ = fmt.Fprint(w, ",")
				}
				_, _ = fmt.Fprintf(w, `{"blockNumber":"%d","hash":"0x%064x"}`, 900+index, index+1)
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
	list := func(url string) (int, error) {
		rows, err := newClient(url, "key", 0, nil, stall).ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, 10)
		return len(rows), err
	}

	if rows, err := list(serve(stall / 4)); err != nil || rows != 10 {
		t.Fatalf("a page arriving for longer than the stall time = %d rows, %v", rows, err)
	}
	if _, err := list(serve(time.Hour)); !errors.Is(err, httpclient.ErrStalled) {
		t.Fatalf("a page that stopped arriving = %v, want it stopped by name", err)
	}
}
