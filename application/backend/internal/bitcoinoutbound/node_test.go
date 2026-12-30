package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
)

func TestSendErrorClassification(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct {
		err  error
		want SendOutcome
	}{
		"already in the utxo set is a confirmed send": {
			err:  &chainbitcoin.RPCError{Code: -27, Message: "Transaction already in block chain"},
			want: SendAccepted,
		},
		"rejected by network rules is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -26, Message: "dust"},
			want: SendRejected,
		},
		"a mempool conflict is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -26, Message: "txn-mempool-conflict"},
			want: SendRejected,
		},
		"missing inputs is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -25, Message: "bad-txns-inputs-missingorspent"},
			want: SendRejected,
		},
		"a transport failure is unknown": {
			err:  errors.New("connection reset by peer"),
			want: SendAmbiguous,
		},
		"a wrapped transport failure is still unknown": {
			err:  fmt.Errorf("post to node: %w", errors.New("context deadline exceeded")),
			want: SendAmbiguous,
		},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, _, _ := classifySendError(testCase.err)
			if outcome != testCase.want {
				t.Fatalf("classified %v as %s, want %s", testCase.err, outcome, testCase.want)
			}
		})
	}
}

// The answers were mapped by count alone, so an answer as long as the question that repeated or
// left out an outpoint read as a mempool spending none of the coins asked about.
func TestTheMempoolReadingMapsEachOutpointToItsOwnAnswer(t *testing.T) {
	t.Parallel()
	first, second, spender := strings.Repeat("a1", 32), strings.Repeat("b2", 32), strings.Repeat("c3", 32)
	asked := []Outpoint{{TxID: first, Vout: 0}, {TxID: second, Vout: 3}}
	answer := func(txid string, vout uint32, spender string) string {
		if spender != "" {
			spender = fmt.Sprintf(`,"spendingtxid":%q`, spender)
		}
		return fmt.Sprintf(`{"txid":%q,"vout":%d%s}`, txid, vout, spender)
	}
	for name, tc := range map[string]struct {
		answers []string
		want    string
	}{
		"each outpoint its own answer":   {[]string{answer(first, 0, ""), answer(second, 3, spender)}, spender},
		"no outpoint spent":              {[]string{answer(first, 0, ""), answer(second, 3, "")}, ""},
		"one outpoint answered twice":    {[]string{answer(first, 0, ""), answer(first, 0, "")}, "refused"},
		"one outpoint left out":          {[]string{answer(first, 0, ""), answer(first, 1, "")}, "refused"},
		"another one's same output":      {[]string{answer(first, 0, ""), answer(first, 3, "")}, "refused"},
		"its own other output":           {[]string{answer(first, 0, ""), answer(second, 0, "")}, "refused"},
		"an answer naming no output":     {[]string{answer(first, 0, ""), fmt.Sprintf(`{"txid":%q}`, second)}, "refused"},
		"answers out of the order asked": {[]string{answer(second, 3, spender), answer(first, 0, "")}, "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			requests := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- string(body)
				_, _ = io.WriteString(w, `{"result":[`+strings.Join(tc.answers, ",")+`],"error":null,"id":1}`)
			}))
			t.Cleanup(server.Close)
			client, err := chainbitcoin.NewNodeClient(chainbitcoin.NodeConfig{Endpoint: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			node, err := NewNodeRPC(client)
			if err != nil {
				t.Fatal(err)
			}
			spenders, err := node.MempoolSpenders(context.Background(), asked)
			// Core takes each coin by its txid as Core spells it, bare hex.
			if request := <-requests; !strings.Contains(request, `{"txid":"`+first+`","vout":0}`) ||
				!strings.Contains(request, `{"txid":"`+second+`","vout":3}`) {
				t.Fatalf("the node was asked %s, want each outpoint's bare txid", request)
			}
			got := strings.Join(spenders, ",")
			if err != nil {
				got = "refused"
				if !strings.Contains(err.Error(), "answered for another outpoint") {
					t.Fatalf("MempoolSpenders = %v, want the outpoint refusal", err)
				}
			}
			if got != tc.want {
				t.Fatalf("MempoolSpenders = %q, want %q", got, tc.want)
			}
		})
	}
}

// A node over HTTP: answer gives a method's result.
func coreNode(t *testing.T, answer func(method string, params json.RawMessage) string) *NodeRPC {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string
			Params json.RawMessage
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		_, _ = io.WriteString(w, `{"result":`+answer(request.Method, request.Params)+`,"error":null,"id":1}`)
	}))
	t.Cleanup(server.Close)
	client, err := chainbitcoin.NewNodeClient(chainbitcoin.NodeConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	node, err := NewNodeRPC(client)
	if err != nil {
		t.Fatal(err)
	}
	return node
}

// A reading counts by this block's height and hash as chain_blocks spells them: both from one answer, or none. A node
// that does not say its saved mempool is loaded gives none either.
func TestTheNodesTipIsOneAnswersHeightAndHash(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("a1", 32)
	tip := fmt.Sprintf(`{"blocks":850000,"headers":850001,"bestblockhash":%q}`, strings.ToUpper(hash))
	for _, tc := range []struct{ chain, mempool, want string }{
		{tip, `{"loaded":true}`, "850000 " + hash},
		{tip, `{"loaded":false}`, "refused"},
		{tip, `{"size":0}`, "refused"},
		{`{"blocks":850000}`, `{"loaded":true}`, "refused"},
		{`null`, `{"loaded":true}`, "refused"},
	} {
		var asked atomic.Int32
		node := coreNode(t, func(method string, _ json.RawMessage) string {
			if method == "getmempoolinfo" {
				return tc.mempool
			}
			asked.Add(1)
			return tc.chain
		})
		tip, err := node.Tip(context.Background())
		got := fmt.Sprintf("%d %s", tip.Position, tip.Hash)
		if err != nil {
			got = "refused"
		}
		if got != tc.want || asked.Load() != 1 {
			t.Fatalf("the tip of %s with the mempool %s is %s (%v) after %d calls, want %s in one", tc.chain, tc.mempool,
				got, err, asked.Load(), tc.want)
		}
	}
}
