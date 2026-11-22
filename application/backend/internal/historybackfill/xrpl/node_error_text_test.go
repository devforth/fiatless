package xrpl

import (
	"context"
	"strings"
	"testing"
)

// The walk's error is stored on the history run and logged: a node's free-text error_message, which can quote a keyed
// path, never reaches it; its error code does.
func TestANodesErrorMessageNeverReachesTheError(t *testing.T) {
	node := &captureNode{response: `{"result":{"error":"lgrIdxsInvalid","error_message":` +
		`"see https://node.example/v1/KEY-0f9e8d7c","status":"error"}}`}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = discovery.LedgersForAccount(context.Background(), walletAddress, testFloorLedger, 1000, nil, 50)
	if err == nil || !strings.Contains(err.Error(), "lgrIdxsInvalid") || strings.Contains(err.Error(), "KEY-0f9e8d7c") {
		t.Fatalf("discover = %v, want the node's code without its message", err)
	}
}
