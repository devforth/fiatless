package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Valid JSON one byte past the ceiling was cut and reported as malformed JSON; it is refused by name.
func TestAnAnswerPastTheCeilingIsNamedNotReadAsMalformed(t *testing.T) {
	t.Parallel()
	for _, size := range []int{maxResponseBytes, maxResponseBytes + 1} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			body, end := `{"result":{"status":"success","validated":true,"ledger_index":7,"account_data":{"Sequence":3,`+
				`"Balance":"25000000","OwnerCount":0,"Flags":0},"engine_result":"tesSUCCESS","tx_json":{"Hash":"AB"},"Pad":"`,
				`"}}`
			_, _ = fmt.Fprint(w, body+strings.Repeat("a", size-len(body)-len(end))+end)
		}))
		node, err := NewNodeRPC(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, readErr := node.AccountState(context.Background(), "rTreasury")
		outcome, _, sendErr := node.Submit(context.Background(), "BLOB")
		server.Close()

		if size == maxResponseBytes {
			if readErr != nil || sendErr != nil || outcome != SendAccepted {
				t.Fatalf("an answer at the ceiling was refused: %v, %v (%s)", readErr, sendErr, outcome)
			}
			continue
		}
		for _, err := range []error{readErr, sendErr} {
			if !errors.Is(err, httpclient.ErrResponseTooLarge) || !strings.Contains(err.Error(), "XRPL_NODE_URL") ||
				strings.Contains(err.Error(), "malformed") {
				t.Fatalf("an answer past the ceiling = %v, want the named refusal and its next step", err)
			}
		}
		// The submit may have been applied: an answer the lane cannot read never reads as a rejection.
		if outcome != SendAmbiguous {
			t.Fatalf("an unread submit answer = %s, want ambiguous", outcome)
		}
	}
}
