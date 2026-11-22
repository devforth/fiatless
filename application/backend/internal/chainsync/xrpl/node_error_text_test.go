package xrpl

import (
	"context"
	"strings"
	"testing"
)

// The scanner logs and stores what a read returns: a node's free-text error_message, which can quote a keyed path,
// never reaches it; its error code does.
func TestANodesErrorMessageNeverReachesTheError(t *testing.T) {
	source := serveLedger(t, `{"result":{"error":"lgrNotFound","error_message":`+
		`"see https://node.example/v1/KEY-0f9e8d7c","status":"error"}}`)
	_, blockErr := source.Block(context.Background(), 101, func(Observation) error { return nil })
	_, headerErr := source.Header(context.Background(), 101)
	_, networkErr := source.NetworkID(context.Background())
	for name, err := range map[string]error{"ledger": blockErr, "header": headerErr, "server_info": networkErr} {
		if err == nil || !strings.Contains(err.Error(), "lgrNotFound") || strings.Contains(err.Error(), "KEY-0f9e8d7c") {
			t.Fatalf("%s: %v, want the node's code without its message", name, err)
		}
	}
}
