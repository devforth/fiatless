package solana

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	solanago "github.com/gagliardetto/solana-go"
)

// The guarded client retries a 429, so a member after the block it already
// handed over must end the read, or the retry hands every transaction over again. One before the block may be retried.
func TestAnAnswerCarryingMoreAfterItsBlockIsRefusedNotRetried(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `","parentSlot":99,`
	block := func(before, after string) string {
		body, _ := io.ReadAll(streamedBlock(head, 2, func(i int) string {
			return streamedTransaction(solanago.Signature{byte(i + 1)}, plainMeta)
		}, `,"blockTime":1,"blockHeight":90`)())
		text := strings.TrimSuffix(string(body), `,"id":1}`) + after + `,"id":1}`
		return strings.Replace(text, `{"jsonrpc":"2.0",`, `{"jsonrpc":"2.0",`+before, 1)
	}
	const rateLimited = `"error":{"code":429,"message":"Too many requests"}`
	for _, test := range []struct {
		name, first string
		asked       int64
		refused     bool
	}{
		{"a 429 after the block", block("", ","+rateLimited), 1, true},
		{"a second block after the block", block("", `,"result":{}`), 1, true},
		{"a 429 before the block", block(rateLimited+",", ""), 2, false},
		// A proxy that serializes a response struct sends "error":null; null is no error.
		{"a null error before the block", block(`"error":null,`, ""), 1, false},
		{"a null error after the block", block("", `,"error":null`), 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var asked atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Method string `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case request.Method == "getBlock" && asked.Add(1) == 1:
					_, _ = io.WriteString(w, test.first)
				case request.Method == "getBlock":
					_, _ = io.WriteString(w, block("", ""))
				case request.Method == "getBlocks":
					_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":[100],"id":1}`)
				default:
					_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32601,"message":"unserved"},"id":1}`)
				}
			}))
			defer server.Close()
			source, err := NewRPCSource(solanaclient.NewRPC(server.URL, 0), RPCSourceConfig{})
			if err != nil {
				t.Fatal(err)
			}
			visits := map[string]int{}
			_, err = source.Block(context.Background(), 100, func(observation Observation) error {
				visits[observation.Signature]++
				return nil
			})
			for signature, count := range visits {
				if count != 1 {
					t.Errorf("transaction %s was handed over %d times in one read", signature, count)
				}
			}
			if len(visits) != 2 {
				t.Errorf("the read handed over %d transactions, want the block's 2", len(visits))
			}
			if asked.Load() != test.asked {
				t.Errorf("getBlock asked %d times, want %d", asked.Load(), test.asked)
			}
			var named *scan.ReadFailure
			if refused := errors.As(err, &named) && named.Reason == NodeAnswerMalformed; refused != test.refused {
				t.Fatalf("read answered %v; refused as %s: %t, want %t", err, NodeAnswerMalformed, refused, test.refused)
			}
			if test.refused && !strings.Contains(err.Error(), "SOLANA_NODE_URL") {
				t.Errorf("the refusal names no next step: %v", err)
			}
			if !test.refused && err != nil {
				t.Errorf("the read answered %v, want the block", err)
			}
		})
	}
}

// A page in the block's place is named by its type: it is the node's text, of any size, and can quote the keyed path.
func TestAnAnswerThatIsNoBlockIsNamedByItsType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"see /v1/SECRETKEY `+strings.Repeat("x", 1<<16)+`"}`)
	}))
	defer server.Close()
	source, err := NewRPCSource(solanaclient.NewRPC(server.URL, 0), RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Block(context.Background(), 100, func(Observation) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "getBlock answered a string, not a block") || len(err.Error()) > 4096 {
		t.Fatalf("Block = %.300v, want the answer named by its type", err)
	}
}
