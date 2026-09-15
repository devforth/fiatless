package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
)

// The canonical scanner reads its three head tags as one batch so the rate
// limiter, which counts HTTP requests, charges one token for them. This pins
// that the restricted client sends a batch as ONE request carrying a JSON
// array, and hands each element its own answer.
func TestBatchCallContextIsOneRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var calls []struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&calls); err != nil {
			http.Error(w, "not a batch: "+err.Error(), http.StatusBadRequest)
			return
		}
		answers := make([]map[string]any, 0, len(calls))
		for _, call := range calls {
			if call.Method != "eth_getBlockByNumber" {
				http.Error(w, "unexpected method "+call.Method, http.StatusBadRequest)
				return
			}
			answer := map[string]any{"jsonrpc": "2.0", "id": call.ID}
			switch call.Params[0] {
			case "latest":
				answer["result"] = map[string]any{"number": "0x32"}
			case "safe":
				answer["error"] = map[string]any{"code": -32000, "message": "unknown block tag"}
			default:
				answer["result"] = nil
			}
			answers = append(answers, answer)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answers)
	}))
	defer server.Close()

	client, err := NewRestrictedEthereumClient(server.URL, 1000, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var latest, safe, finalized map[string]any
	batch := []rpc.BatchElem{
		{Method: "eth_getBlockByNumber", Args: []any{"latest", false}, Result: &latest},
		{Method: "eth_getBlockByNumber", Args: []any{"safe", false}, Result: &safe},
		{Method: "eth_getBlockByNumber", Args: []any{"finalized", false}, Result: &finalized},
	}
	if err := client.BatchCallContext(context.Background(), batch); err != nil {
		t.Fatalf("batch call: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("a batch of three took %d HTTP requests, want 1", requests.Load())
	}
	if batch[0].Error != nil || latest["number"] != "0x32" {
		t.Fatalf("latest element: result=%v err=%v", latest, batch[0].Error)
	}
	if batch[1].Error == nil {
		t.Fatal("the safe element's error was not handed to its element")
	}
	if batch[2].Error != nil || finalized != nil {
		t.Fatalf("finalized element: a null result should decode to nothing, got %v err=%v", finalized, batch[2].Error)
	}
	var uninitialised *EthereumClient
	if err := uninitialised.BatchCallContext(context.Background(), batch); err != ErrUninitialized {
		t.Fatalf("uninitialised client batch error = %v", err)
	}
}
