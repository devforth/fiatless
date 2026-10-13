package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

// For the launch checklist test in app_test: the server imports app, so only an external package serves /readyz.
func MainnetTronNode(t *testing.T) string { return mainnetTronNode(t) }

func VerifiedDatabaseDSN(t *testing.T, admin *gorm.DB) string { return verifiedDatabaseDSN(t, admin) }

// A mainnet EVM node with the trace method the checklist requires, and decimals() for each token contract.
func PilotEVMNode(t *testing.T, chainID int64, decimals map[string]int) string {
	t.Helper()
	head := &atomic.Int64{}
	head.Store(100)
	upstream := evmTestHandler(t, chainID, head)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
			ID     json.RawMessage   `json:"id"`
		}
		_ = json.Unmarshal(raw, &request)
		// eth_getCode names the account first; eth_call passes the call object.
		var call struct{ To, Data string }
		if len(request.Params) > 0 {
			if request.Method == "eth_call" {
				_ = json.Unmarshal(request.Params[0], &call)
			} else {
				_ = json.Unmarshal(request.Params[0], &call.To)
			}
		}
		places, token := decimals[strings.ToLower(call.To)]
		var result any
		switch {
		case request.Method == "debug_traceBlockByNumber":
			result = []any{}
		case token && request.Method == "eth_getCode":
			result = "0x6080"
		case token && request.Method == "eth_call" && call.Data == "0x313ce567":
			result = fmt.Sprintf("0x%064x", places)
		case token && request.Method == "eth_call":
			result = "0x"
		default:
			upstream.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	t.Cleanup(node.Close)
	return node.URL
}
