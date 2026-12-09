package xrpl

// Round 30's reproduction, inverted: a ledger answer that is not the whole ledger is refused by name, so the scanner
// never moves past a ledger that held a payout and its absence proof never passes on it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

func serveLedger(t *testing.T, body string) *Source {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(node.Close)
	source, err := NewSource(SourceConfig{URL: node.URL, Client: node.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// members is the ledger object's members after its header: the transaction tree and the list, as a node sends them.
func ledgerWith(members string) string {
	header := testBlockHeader()
	return fmt.Sprintf(`{"result":{"ledger":{"close_time":%d,"closed":true,"ledger_hash":%q,`+
		`"ledger_index":"%d","parent_hash":%q,%s},"ledger_hash":%q,"ledger_index":%d,"status":"success",`+
		`"validated":true}}`, header.BlockTime.Unix()-rippleEpochOffset, header.Hash, header.Position,
		header.ParentHash, members, header.Hash, header.Position)
}

func TestALedgerAnswerThatDropsItsTransactionsIsRefused(t *testing.T) {
	header := testBlockHeader()
	tree := `"transaction_hash":"` + strings.Repeat("AB", 32) + `"`
	emptyTree := `"transaction_hash":"` + strings.Repeat("0", 64) + `"`
	at := func(indexes ...int) string {
		var listed []string
		for _, index := range indexes {
			metadata := strings.Replace(paymentMetadata(senderAddress, recipientAddress),
				`"TransactionIndex": 0`, fmt.Sprintf(`"TransactionIndex": %d`, index), 1)
			listed = append(listed, fmt.Sprintf(v1Transaction, senderAddress, recipientAddress,
				testHash(byte(21+index)), metadata))
		}
		return `"transactions":[` + strings.Join(listed, ",") + `]`
	}
	for _, c := range []struct {
		name, members, because string
	}{
		{"a null list under a non-empty tree", tree + `,"transactions":null`, "as <nil>, not a list"},
		{"an empty list under a non-empty tree", tree + `,"transactions":[]`, "lists 0 transactions under"},
		{"index 1 of 0 to 2 left out", tree + "," + at(0, 2), "not each TransactionIndex from 0 to 1"},
		{"a list that starts past 0", tree + "," + at(1), "not each TransactionIndex from 0 to 0"},
		{"a repeated index", tree + "," + at(0, 0), "reports transaction index 0 twice"},
		{"a transaction under the empty tree", emptyTree + "," + at(0), "lists 1 transactions under"},
		{"a second list", tree + "," + at(0) + `,"transactions":[]`, "lists its transactions twice"},
		{"no transaction tree", at(0), "names no transaction tree"},
		{"no list", tree, "came without its transactions"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := serveLedger(t, ledgerWith(c.members)).Block(context.Background(), header.Position,
				func(Observation) error { return nil })
			var named *scan.ReadFailure
			if !errors.As(err, &named) || named.Reason != NodeLedgerIncomplete || !strings.Contains(err.Error(), c.because) {
				t.Fatalf("read = %v, want the named %s refusal saying %q", err, NodeLedgerIncomplete, c.because)
			}
		})
	}
	for _, c := range []struct {
		name, members string
		want          int
	}{
		{"an empty validated ledger", emptyTree + `,"transactions":[]`, 0},
		{"one payment", tree + "," + at(0), 1},
		{"three in the node's order", tree + "," + at(2, 0, 1), 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			read := 0
			got, err := serveLedger(t, ledgerWith(c.members)).Block(context.Background(), header.Position,
				func(Observation) error { read++; return nil })
			if err != nil || got.Hash != header.Hash || read != c.want {
				t.Fatalf("read %d of %d transactions, header %+v: %v", read, c.want, got, err)
			}
		})
	}
}
