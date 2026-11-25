package xrploutbound

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// rippled spells the index as a number in the result and as a string elsewhere; an unvalidated answer names none.
func TestTheValidatedLedgerIsReadAsTheNodeSpellsIt(t *testing.T) {
	t.Parallel()
	for result, want := range map[string]uint32{
		`{"ledger_index":4200,"validated":true,"status":"success"}`:   4200,
		`{"ledger_index":"4201","validated":true,"status":"success"}`: 4201,
		`{"ledger_index":4202,"validated":false,"status":"success"}`:  0,
		`{"validated":true,"status":"success"}`:                       0,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			var call struct {
				Method string           `json:"method"`
				Params []map[string]any `json:"params"`
			}
			if err := json.NewDecoder(request.Body).Decode(&call); err != nil || call.Method != "ledger" ||
				len(call.Params) != 1 || call.Params[0]["ledger_index"] != "validated" {
				http.Error(w, "not the validated ledger", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"result":%s}`, result)
		}))
		node, err := NewNodeRPC(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		index, err := node.ValidatedLedger(context.Background())
		server.Close()
		if index != want || (err == nil) != (want != 0) {
			t.Fatalf("%s: ledger = %d, %v; want %d", result, index, err, want)
		}
	}
}
