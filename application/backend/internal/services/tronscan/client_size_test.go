package tronscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// 50 rows whose memos fill 500 KB transactions pass 32 MiB, where the page used to be cut and read as malformed.
func TestAPageOfLargeTransactionsPastThirtyTwoMiBIsRead(t *testing.T) {
	memo := strings.Repeat("6d", 400_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"total":50,"rangeTotal":50,"data":[`)
		for index := range 50 {
			if index > 0 {
				_, _ = fmt.Fprint(w, ",")
			}
			_, _ = fmt.Fprintf(w, `{"block":%d,"timestamp":%d,"data":%q,"contractData":{"data":%q}}`,
				900+index, 1700000000000+index, memo, memo)
		}
		_, _ = fmt.Fprint(w, `]}`)
	}))
	defer server.Close()

	page, err := NewClient(server.URL, "", 0, nil).ListTransactions(context.Background(), "Tw", 0, 0, 0, 50)
	if err != nil {
		t.Fatalf("a valid 76 MB page was refused: %v", err)
	}
	if page.Total != 50 || len(page.Rows) != 50 || page.Rows[49].Block != 949 {
		t.Fatalf("page = %d rows of %d, want all 50", len(page.Rows), page.Total)
	}
}

// Only /api/transaction reads past 32 MiB, and none of its pages lists more rows than asked: a body of empty rows
// would otherwise decode into gigabytes.
func TestOnlyTheTransactionsPageReadsPastThirtyTwoMiBAndNoPageListsMoreThanAsked(t *testing.T) {
	transfers := `{"total":1,"token_transfers":[{"transaction_id":"` + strings.Repeat("a", 33<<20) + `"}]}`
	rows := `{"total":51,"data":[` + strings.TrimSuffix(strings.Repeat(`{"block":9},`, 51), ",") + `]}`
	for name, body := range map[string]string{"token transfers": transfers, "transactions": rows} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, body)
		}))
		client := NewClient(server.URL, "", 0, nil)
		var err error
		if name == "token transfers" {
			_, err = client.ListTRC20Transfers(context.Background(), "Tw", "Tc", 0, 0, 0, 50)
		} else {
			_, err = client.ListTransactions(context.Background(), "Tw", 0, 0, 0, 50)
		}
		server.Close()
		want := httpclient.ErrResponseTooLarge
		if name == "transactions" {
			want = httpclient.ErrTooManyRows
		}
		if !errors.Is(err, want) {
			t.Fatalf("%s = %v, want %v", name, err, want)
		}
	}
}

// Every list decodes a row at a time and no more rows than asked: 4 million empty rows in 12 MB once decoded into
// about a gigabyte. A page of exactly the rows asked still reads.
func TestAPageOfEmptyRowsDecodesIntoNothing(t *testing.T) {
	const asked = 50
	empties := func(rows int) string { return strings.TrimSuffix(strings.Repeat(`{},`, rows), ",") }
	reads := map[string]struct {
		body  string
		fits  int
		count func(*Client) (int, error)
	}{
		"TRC-20 transfers": {`{"total":1,"token_transfers":[%s]}`, asked, func(c *Client) (int, error) {
			page, err := c.ListTRC20Transfers(context.Background(), "Tw", "Tc", 0, 0, 0, asked)
			return len(page.Transfers), err
		}},
		"TRC-20 transfers under data": {`{"total":1,"data":[%s]}`, asked, func(c *Client) (int, error) {
			page, err := c.ListTRC20Transfers(context.Background(), "Tw", "Tc", 0, 0, 0, asked)
			return len(page.Transfers), err
		}},
		"transactions": {`{"total":1,"data":[%s]}`, asked, func(c *Client) (int, error) {
			page, err := c.ListTransactions(context.Background(), "Tw", 0, 0, 0, asked)
			return len(page.Rows), err
		}},
		"blocks by number": {`{"data":[%s]}`, maxBlockRows, func(c *Client) (int, error) {
			_, _, err := c.BlockByNumber(context.Background(), 7)
			return maxBlockRows, err
		}},
	}
	for name, read := range reads {
		for _, rows := range []int{read.fits, 4 << 20} {
			body := fmt.Sprintf(read.body, empties(rows))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, body)
			}))
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			got, err := read.count(NewClient(server.URL, "", 0, nil))
			runtime.ReadMemStats(&after)
			server.Close()
			allocated := after.TotalAlloc - before.TotalAlloc
			if rows == read.fits {
				if err != nil || got != read.fits {
					t.Fatalf("%s: the rows asked = %d, %v", name, got, err)
				}
				continue
			}
			// The body, the copy its envelope keeps and the sending are 12 MB each; at most fits rows decode.
			if !errors.Is(err, httpclient.ErrTooManyRows) || allocated > 96<<20 {
				t.Fatalf("%s: 4 million empty rows = %v, %d MiB allocated; want them refused before decoding",
					name, err, allocated>>20)
			}
		}
	}
}
