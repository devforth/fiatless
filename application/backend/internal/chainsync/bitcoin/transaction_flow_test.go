package bitcoin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestTransactionFlowPreservesAllInputsOutputsAndExactAmounts(t *testing.T) {
	txHash, blockHash, previous := strings.Repeat("ab", 32), strings.Repeat("cd", 32), strings.Repeat("ef", 32)
	transaction := fmt.Sprintf(`{"txid":%q,"blockhash":%q,"vin":[
		{"txid":%q,"vout":0,"prevout":{"value":20999999.99999999,"scriptPubKey":{"address":"input-address","type":"witness_v1_taproot","hex":"5120"}}},
		{"txid":%q,"vout":1,"prevout":{"value":0,"scriptPubKey":{"type":"nonstandard","hex":"00"}}}],
		"vout":[{"n":0,"value":1.00000001,"scriptPubKey":{"address":"output-address"}},
		{"n":1,"value":0,"scriptPubKey":{"type":"nulldata","hex":"6a"}}]}`, txHash, blockHash, previous, previous)
	calls := 0
	client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var request nodeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.Method != "getrawtransaction" || len(request.Params) != 3 || request.Params[0] != txHash || request.Params[2] != blockHash {
			t.Errorf("unexpected node request: %#v", request)
		}
		fmt.Fprintf(w, `{"result":%s}`, transaction)
	})
	flow, err := client.TransactionFlow(context.Background(), "0x"+txHash, "0x"+blockHash)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(flow.Inputs) != 2 || len(flow.Outputs) != 2 {
		t.Fatalf("flow was dropped or fetched repeatedly: calls=%d flow=%#v", calls, flow)
	}
	if *flow.Inputs[0].ValueSats != "2099999999999999" || *flow.Inputs[1].ValueSats != "0" || flow.Outputs[0].ValueSats != "100000001" {
		t.Fatalf("amount precision lost: %#v", flow)
	}
	if flow.Outputs[1].Address != "" || flow.Outputs[1].ValueSats != "0" || flow.Outputs[1].ScriptHex != "6a" || flow.Inputs[1].ScriptType != "nonstandard" {
		t.Fatalf("script-only entries lost: %#v", flow)
	}
}

func TestTransactionFlowBlockFallbackAndUnknownPrevouts(t *testing.T) {
	txHash, blockHash, previous := strings.Repeat("ab", 32), strings.Repeat("cd", 32), strings.Repeat("ef", 32)
	for _, scenario := range []string{"raw method unsupported", "missing prevout", "block unavailable", "prevout recovered", "coinbase"} {
		t.Run(scenario, func(t *testing.T) {
			vin := fmt.Sprintf(`{"txid":%q,"vout":2}`, previous)
			if scenario == "coinbase" {
				vin = `{"coinbase":"0123"}`
			}
			transaction := fmt.Sprintf(`{"txid":%q,"blockhash":%q,"vin":[%s],"vout":[{"n":0,"value":0,"scriptPubKey":{"type":"nulldata"}}]}`, txHash, blockHash, vin)
			calls := []string{}
			client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
				var request nodeRequest
				_ = json.NewDecoder(r.Body).Decode(&request)
				calls = append(calls, request.Method)
				if (request.Method == "getrawtransaction" && scenario == "raw method unsupported") || (request.Method == "getblock" && scenario == "block unavailable") {
					fmt.Fprint(w, `{"error":{"code":-1,"message":"unavailable"}}`)
				} else if request.Method == "getblock" {
					blockTransaction := transaction
					if scenario == "prevout recovered" {
						blockTransaction = strings.Replace(transaction, `"vout":2}`, `"vout":2,"prevout":{"value":0.00000123,"scriptPubKey":{"address":"resolved-address"}}}`, 1)
					}
					fmt.Fprintf(w, `{"result":{"hash":%q,"tx":[%s]}}`, blockHash, blockTransaction)
				} else {
					fmt.Fprintf(w, `{"result":%s}`, transaction)
				}
			})
			flow, err := client.TransactionFlow(context.Background(), txHash, blockHash)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "prevout recovered" {
				if len(flow.Inputs) != 1 || flow.Inputs[0].ValueSats == nil || *flow.Inputs[0].ValueSats != "123" || flow.Inputs[0].Address != "resolved-address" {
					t.Fatalf("block fallback did not recover prevout: %#v", flow)
				}
				return
			}
			if len(flow.Inputs) != 1 || flow.Inputs[0].ValueSats != nil || len(flow.Outputs) != 1 {
				t.Fatalf("unknown previous value must stay present and null: %#v", flow)
			}
			if scenario == "coinbase" {
				if !flow.Inputs[0].Coinbase || len(calls) != 1 {
					t.Fatalf("coinbase should not fetch prevout: %#v calls=%v", flow, calls)
				}
			} else if len(calls) != 2 || flow.Inputs[0].Coinbase {
				t.Fatalf("missing prevout fallback lost: %#v calls=%v", flow, calls)
			}
		})
	}
}

func TestTransactionFlowRejectsWrongIdentityAndMalformedMoney(t *testing.T) {
	txHash, blockHash, previous := strings.Repeat("ab", 32), strings.Repeat("cd", 32), strings.Repeat("ef", 32)
	valid := fmt.Sprintf(`{"txid":%q,"blockhash":%q,"vin":[{"txid":%q,"vout":0}],"vout":[{"n":0,"value":1}]}`, txHash, blockHash, previous)
	cases := map[string]string{
		"wrong tx":           strings.Replace(valid, txHash, previous, 1),
		"wrong block":        strings.Replace(valid, blockHash, previous, 1),
		"fractional satoshi": strings.Replace(valid, `"value":1`, `"value":0.000000001`, 1),
		"negative amount":    strings.Replace(valid, `"value":1`, `"value":-1`, 1),
		"missing value":      strings.Replace(valid, `,"value":1`, "", 1),
		"missing index":      strings.Replace(valid, `"n":0,`, "", 1),
		"empty transaction":  `{}`,
		"empty arrays":       fmt.Sprintf(`{"txid":%q,"blockhash":%q,"vin":[],"vout":[]}`, txHash, blockHash),
	}
	for name, transaction := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"result":%s}`, transaction)
			})
			if _, err := client.TransactionFlow(context.Background(), txHash, blockHash); err == nil {
				t.Fatal("malformed or mismatched transaction was accepted")
			}
		})
	}
}
