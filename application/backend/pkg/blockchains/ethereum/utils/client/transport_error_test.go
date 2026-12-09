package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

func TestRestrictedEthereumClientRedirectErrorRedactsSourceAndTargetCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://operator:redirect-secret@127.0.0.1/private?token=redirect-token")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	client, err := NewRestrictedEthereumClient(
		server.URL+"/source-path-secret?token=source-query-secret", 1000, true,
	)
	if err != nil {
		t.Fatalf("construct restricted client: %v", err)
	}
	defer client.Close()
	_, err = client.BlockNumber(context.Background())
	if !errors.Is(err, httpclient.ErrRedirectRefused) {
		t.Fatalf("redirect error = %v, want ErrRedirectRefused", err)
	}
	for _, secret := range []string{
		"source-path-secret", "source-query-secret", "operator", "redirect-secret", "redirect-token", server.URL,
	} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redirect error leaked %q: %v", secret, err)
		}
	}
}

func TestRestrictedEthereumClientDialPolicyErrorRedactsEndpoint(t *testing.T) {
	client, err := NewRestrictedEthereumClient(
		"http://127.0.0.1:8545/path-secret?token=query-secret", 1000, false,
	)
	if err != nil {
		t.Fatalf("construct restricted client: %v", err)
	}
	defer client.Close()
	_, err = client.BlockNumber(context.Background())
	if !errors.Is(err, httpclient.ErrNonPublicAddress) {
		t.Fatalf("dial-policy error = %v, want ErrNonPublicAddress", err)
	}
	for _, secret := range []string{"127.0.0.1", "8545", "path-secret", "query-secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("dial-policy error leaked %q: %v", secret, err)
		}
	}
	// L26-07: the stand-in says the URL is withheld, not a host an operator would think is misconfigured.
	if !strings.Contains(err.Error(), `"http://node-url-withheld.invalid"`) {
		t.Fatalf("dial-policy error %v does not say the node URL is withheld", err)
	}
	var stream json.RawMessage
	if err := client.StreamCall(context.Background(), "eth_blockNumber", nil, func(s *httpclient.JSONStream) error {
		return s.Decode(&stream)
	}); err == nil || !strings.Contains(err.Error(), `"http://node-url-withheld.invalid"`) {
		t.Fatalf("a streamed call's error %v does not say the node URL is withheld", err)
	}
}

func TestNewRestrictedEthereumClientRedactsCredentialURL(t *testing.T) {
	secret := "never-log-this-rpc-password"
	_, err := NewRestrictedEthereumClient("http://operator:"+secret+"@rpc.example.test", 1, false)
	if err == nil {
		t.Fatal("credential-bearing endpoint returned nil")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "operator") ||
		strings.Contains(err.Error(), "rpc.example.test") {
		t.Fatalf("restricted RPC constructor leaked endpoint: %v", err)
	}
}

func TestRestrictedEthereumClientAllowsPrivateJSONRPCOnlyWithOverride(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			JSONRPC string          `json:"jsonrpc"`
			Method  string          `json:"method"`
			ID      json.RawMessage `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Method != "eth_blockNumber" {
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      request.ID,
			"result":  "0x2a",
		})
	}))
	defer server.Close()

	client, err := NewRestrictedEthereumClient(server.URL, 1000, true)
	if err != nil {
		t.Fatalf("construct allow-private client: %v", err)
	}
	defer client.Close()
	block, err := client.BlockNumber(context.Background())
	if err != nil {
		t.Fatalf("read block number: %v", err)
	}
	if block != 42 {
		t.Fatalf("block number = %d, want 42", block)
	}
}

// go-ethereum's own Close does nothing over HTTP, so a closed client kept its keep-alive connection.
func TestClosingARestrictedEthereumClientClosesItsConnection(t *testing.T) {
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": "0x2a"})
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()

	client, err := NewRestrictedEthereumClient(server.URL, 1000, true)
	if err != nil {
		t.Fatalf("construct the client: %v", err)
	}
	if _, err := client.BlockNumber(context.Background()); err != nil {
		t.Fatalf("read block number: %v", err)
	}
	client.Close()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the closed client still holds its connection to the node")
	}
}
