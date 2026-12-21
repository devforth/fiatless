package xrpl

import (
	"context"
	"fmt"
	"strconv"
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

// A field a check refuses is named by the check alone, never by its text: a proxy's page there can quote the request's
// keyed path. A code stays named while it is one word.
func TestAPageInAFieldTheNodeFillsNeverReachesTheError(t *testing.T) {
	page := strconv.Quote("Cannot POST /v1/SECRETKEY " + strings.Repeat("x", 1<<12))
	header := testBlockHeader()
	nothing := func(Observation) error { return nil }
	block := func(body string) error {
		_, err := serveLedger(t, body).Block(context.Background(), header.Position, nothing)
		return err
	}
	ledgerIndex := strings.Replace(ledgerWith(`"transaction_hash":"`+strings.Repeat("0", 64)+`","transactions":[]`),
		fmt.Sprintf(`"ledger_index":"%d"`, header.Position), `"ledger_index":`+page, 1)
	for name, err := range map[string]error{
		"transaction tree": block(ledgerWith(`"transaction_hash":` + page + `,"transactions":[]`)),
		"ledger index":     block(ledgerIndex),
		"error member":     block(`{"result":{"error":` + page + `,"status":"error"}}`),
		"build version": func() error {
			_, err := serveLedger(t, `{"result":{"info":{"build_version":`+page+`},"status":"success"}}`).
				NetworkID(context.Background())
			return err
		}(),
	} {
		if err == nil || strings.Contains(err.Error(), "SECRETKEY") || len(err.Error()) > 1024 {
			t.Errorf("%s: %.300v, want the check named without the node's text", name, err)
		}
	}
}
