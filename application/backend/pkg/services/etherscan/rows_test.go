package etherscan

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"fiatless/pkg/httpclient"
)

// Rows decode one at a time and no more than the page asked: 8 million empty rows in 24 MB once decoded into
// some 3.5 GB. A page of exactly the rows asked still reads.
func TestAPageOfEmptyRowsDecodesIntoNothing(t *testing.T) {
	const asked = 100
	empties := func(rows int) string { return "[" + strings.TrimSuffix(strings.Repeat(`{},`, rows), ",") + "]" }
	reads := map[string]func(*Client) (int, error){
		"txlist": func(c *Client) (int, error) {
			rows, err := c.ListNormalTransactions(context.Background(), 1, "0xabc", 0, 10, 1, asked)
			return len(rows), err
		},
		"getLogs": func(c *Client) (int, error) {
			logs, err := c.ListERC20TransferLogs(context.Background(), 1, "0xdef",
				"0x00000000000000000000000000000000000000aa", false, 0, 10, 1, asked)
			return len(logs), err
		},
	}
	for name, read := range reads {
		for _, rows := range []int{asked, 8 << 20} {
			client, _ := newTestClient(t, ok(empties(rows)))
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			got, err := read(client)
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			if rows == asked {
				if err != nil || got != asked {
					t.Fatalf("%s: the rows asked = %d, %v", name, got, err)
				}
				continue
			}
			// The body, the copy its envelope keeps and the sending are 24 MB each; at most 100 rows decode.
			if !errors.Is(err, httpclient.ErrTooManyRows) || allocated > 160<<20 {
				t.Fatalf("%s: 8 million empty rows = %v, %d MiB allocated; want them refused before decoding",
					name, err, allocated>>20)
			}
		}
	}
}
