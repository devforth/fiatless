package mainnetcorpus

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
)

// One JSON-RPC call and the node's answer to it, byte for byte; Status is the HTTP status the answer came with.
type rpcExchange struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

func (e rpcExchange) key() string { return e.Method + " " + string(e.Params) }

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// Re-encoded with exact numbers and sorted keys, so the same call always finds the same answer.
func (r rpcRequest) key() (string, error) {
	params := r.Params
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage("[]")
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", fmt.Errorf("decode the params of %s: %w", r.Method, err)
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return rpcExchange{Method: r.Method, Params: normalized}.key(), nil
}

// The product's restricted client, on the recorded node of chain ("ethereum" or "bsc", or either with "-traced").
func EVM(t testing.TB, chain string) *client.EthereumClient {
	t.Helper()
	answers, err := openCorpus(chain+".json.gz", rpcExchange.key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(&evmServer{t: t, answers: answers})
	t.Cleanup(server.Close)
	node, err := client.NewRestrictedEthereumClient(server.URL, 1000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	return node
}

type evmServer struct {
	t       testing.TB
	answers map[string]rpcExchange
}

func (s *evmServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	trimmed := bytes.TrimSpace(body)
	batch := len(trimmed) > 0 && trimmed[0] == '['
	var requests []rpcRequest
	if batch {
		err = json.Unmarshal(trimmed, &requests)
	} else {
		var one rpcRequest
		err = json.Unmarshal(trimmed, &one)
		requests = []rpcRequest{one}
	}
	if err != nil || len(requests) == 0 {
		http.Error(w, "not a JSON-RPC request", http.StatusBadRequest)
		return
	}
	answers := make([]json.RawMessage, len(requests))
	for index, request := range requests {
		key, err := request.key()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		exchange, ok := s.answers[key]
		if !ok {
			s.t.Errorf("the mainnet corpus has no answer for %s (see package mainnetcorpus)", key)
			http.Error(w, "no recorded answer", http.StatusNotImplemented)
			return
		}
		// A refused request is refused whole, as the node refused it.
		if exchange.Status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(exchange.Status)
			_, _ = w.Write(exchange.Body)
			return
		}
		if answers[index], err = withID(exchange.Body, request.ID); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if batch {
		_ = json.NewEncoder(w).Encode(answers)
		return
	}
	_, _ = w.Write(answers[0])
}

// The client matches answers to calls by id, so the recorded answer takes the caller's.
func withID(body, id json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if len(id) > 0 {
		fields["id"] = id
	}
	return json.Marshal(fields)
}
