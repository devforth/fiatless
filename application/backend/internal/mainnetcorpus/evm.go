package mainnetcorpus

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
)

// What the corpus was recorded from; a replay never dials them. PublicNode answers no trace method, so traced
// blocks come from drpc's keyless tier.
var evmEndpoints = map[string]string{
	"ethereum":        "https://ethereum-rpc.publicnode.com",
	"bsc":             "https://bsc-rpc.publicnode.com",
	"ethereum-traced": "https://eth.drpc.org",
	"bsc-traced":      "https://bsc.drpc.org",
}

// The largest recorded answer, a mainnet block's receipts, is about 1.5 MB; a cut-off answer fails to compact.
const maxRecordedAnswerBytes = 32 << 20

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

// The product's restricted client, on the recorded node of chain ("ethereum" or "bsc").
func EVM(t testing.TB, chain string) *client.EthereumClient {
	t.Helper()
	endpoint, ok := evmEndpoints[chain]
	if !ok {
		t.Fatalf("the mainnet corpus has no EVM chain %q", chain)
	}
	answers, err := openCorpus(chain+".json.gz", rpcExchange.key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(&evmServer{t: t, corpus: answers, endpoint: endpoint})
	t.Cleanup(server.Close)
	node, err := client.NewRestrictedEthereumClient(server.URL, 1000, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	return node
}

type evmServer struct {
	t        testing.TB
	corpus   *corpus[rpcExchange]
	endpoint string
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
	keys := make([]string, len(requests))
	missing := false
	for index, request := range requests {
		if keys[index], err = request.key(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, ok := s.corpus.lookup(keys[index]); !ok {
			missing = true
		}
	}
	if missing && Recording() {
		if err := s.record(trimmed, requests, keys, batch); err != nil {
			s.t.Errorf("record %s: %v", keys[0], err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}

	answers := make([]json.RawMessage, len(requests))
	for index, request := range requests {
		exchange, ok := s.corpus.lookup(keys[index])
		if !ok {
			s.t.Errorf("the mainnet corpus has no answer for %s; re-record it (see package mainnetcorpus)", keys[index])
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

// Forwards the request as the product sent it, batch and all, and keeps each answer under its call.
func (s *evmServer) record(body []byte, requests []rpcRequest, keys []string, batch bool) error {
	var status int
	var answers []json.RawMessage
	// A public balancer may refuse a burst or answer from a backend a block behind: asked again, not kept.
	for attempt := 1; ; attempt++ {
		var err error
		if status, answers, err = s.forward(body, requests, batch); err != nil {
			return err
		}
		if !(refusedForLoad(status) && attempt < loadRefusalAttempts ||
			slices.ContainsFunc(answers, lagging) && attempt < 5) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	for index, request := range requests {
		s.corpus.store(exchangeOf(keys[index], request, status, answers[index]))
	}
	return nil
}

// The node's answer to each request; a refused batch answers every request with its one body.
func (s *evmServer) forward(body []byte, requests []rpcRequest, batch bool) (int, []json.RawMessage, error) {
	time.Sleep(recordPause)
	request, err := http.NewRequest(http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxRecordedAnswerBytes))
	if err != nil {
		return 0, nil, err
	}
	compacted := new(bytes.Buffer)
	if err := json.Compact(compacted, answer); err != nil {
		return 0, nil, fmt.Errorf("the node answered HTTP %d with no JSON: %.200s", response.StatusCode, answer)
	}
	answers := make([]json.RawMessage, len(requests))
	if response.StatusCode != http.StatusOK || !batch {
		for index := range answers {
			answers[index] = compacted.Bytes()
		}
		return response.StatusCode, answers, nil
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(compacted.Bytes(), &elements); err != nil {
		return 0, nil, fmt.Errorf("decode the batch answer: %w", err)
	}
	byID := map[string]json.RawMessage{}
	for _, element := range elements {
		var envelope struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(element, &envelope); err != nil {
			return 0, nil, err
		}
		byID[string(envelope.ID)] = element
	}
	for index, request := range requests {
		element, ok := byID[string(request.ID)]
		if !ok {
			return 0, nil, fmt.Errorf("the batch answer has no element for %s", request.Method)
		}
		answers[index] = element
	}
	return http.StatusOK, answers, nil
}

// drpc's keyless tier refuses about two BSC requests in three with 429, at any rate.
const loadRefusalAttempts = 30

func refusedForLoad(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// A block, receipt or transaction the tests ask about exists, so null is a lagging backend's answer (the unknown
// hash keeps its null after the last attempt).
func lagging(answer json.RawMessage) bool {
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	// A null error is no error.
	return json.Unmarshal(answer, &envelope) == nil && (len(envelope.Error) == 0 || string(envelope.Error) == "null") &&
		(len(envelope.Result) == 0 || string(envelope.Result) == "null")
}

func exchangeOf(key string, request rpcRequest, status int, body json.RawMessage) rpcExchange {
	params := json.RawMessage(key[len(request.Method)+1:])
	return rpcExchange{Method: request.Method, Params: params, Status: status, Body: body}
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
