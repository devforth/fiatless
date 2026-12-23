package xrploutbound

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The task's error is stored in task_health and logged: a node's free-text error_message, which can quote a keyed
// path, never reaches it; its error code does.
func TestANodesErrorMessageNeverReachesTheError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"error":"slowDown","error_message":` +
			`"see https://node.example/v1/KEY-0f9e8d7c","status":"error"}}`))
	}))
	t.Cleanup(server.Close)
	node, err := NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = node.AccountState(context.Background(), treasuryAddress)
	if err == nil || !strings.Contains(err.Error(), "slowDown") || strings.Contains(err.Error(), "KEY-0f9e8d7c") {
		t.Fatalf("AccountState = %v, want the node's code without its message", err)
	}
	// A submit's engine_result_message is the node's own text as well.
	submitted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"engine_result":"tefPAST_SEQ","engine_result_message":` +
			`"see https://node.example/v1/KEY-0f9e8d7c","status":"success","tx_json":{"hash":"` +
			strings.Repeat("AB", 32) + `"}}}`))
	}))
	t.Cleanup(submitted.Close)
	if node, err = NewNodeRPC(submitted.URL, submitted.Client()); err != nil {
		t.Fatal(err)
	}
	if _, _, err = node.Submit(context.Background(), "00"); err == nil || !strings.Contains(err.Error(), "tefPAST_SEQ") ||
		strings.Contains(err.Error(), "KEY-0f9e8d7c") {
		t.Fatalf("Submit = %v, want the engine result without its message", err)
	}
	// And so is a refused request's status text.
	refused := httptest.NewServer(testutil.AnswerStatusText("see /v1/KEY-0f9e8d7c " + strings.Repeat("x", 1<<16)))
	t.Cleanup(refused.Close)
	if node, err = NewNodeRPC(refused.URL, refused.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err = node.AccountState(context.Background(), treasuryAddress); err == nil ||
		!strings.HasSuffix(err.Error(), "returned HTTP 503") {
		t.Fatalf("AccountState = %.300v, want the status without its text", err)
	}
}
