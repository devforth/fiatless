package bitcoin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAnAmountIsReadOnlyAsCoreWritesIt(t *testing.T) {
	for raw, want := range map[string]int64{
		"0": 0, "6.25": 625_000_000, "6.25000000": 625_000_000, "0.00000001": 1, "21000000": 2_100_000_000_000_000,
		"20999999.97690000": 2_099_999_997_690_000,
	} {
		var amount rpcAmount
		if err := json.Unmarshal([]byte(raw), &amount); err != nil || amount.sat != want {
			t.Errorf("%s = %d, %v; want %d sat", raw, amount.sat, err, want)
		}
	}
	for raw, want := range map[string]string{
		"0.000000001": "not a whole number of satoshis", "21000000.00000001": "exceeds the total supply",
		"1e-8": "not a plain decimal", "1E2": "not a plain decimal", "-1": "not a plain decimal",
		"123456789": "not a plain decimal", "1.5e0": "not a plain decimal",
		`"0.1"`: "not a plain decimal", "1e-99999999": "not a plain decimal", "1e99999999": "not a plain decimal",
		"0." + strings.Repeat("0", 100_000) + "1": "not a plain decimal",
	} {
		var amount rpcAmount
		if err := json.Unmarshal([]byte(raw), &amount); err == nil || !strings.Contains(err.Error(), want) ||
			len(err.Error()) > 200 {
			t.Errorf("%.20s = %v, want a short refusal saying %q", raw, err, want)
		}
	}
}

// Round 29's reproductions: 12 bytes of exponent through the node client and the block source took a gigabyte, built a
// 100 MB error, or ran past their deadline. Each is now refused at once, in a few words.
func TestAHugeExponentInANodesValueIsRefusedAtOnce(t *testing.T) {
	read := func(value string) (time.Duration, error) {
		hash := fmt.Sprintf("%064x", 0xb10c)
		node := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.Method == "getblockhash" {
				fmt.Fprintf(w, `{"result":%q,"error":null,"id":1}`, hash)
				return
			}
			fmt.Fprintf(w, `{"result":{"hash":%q,"height":870001,"time":1700000000,"previousblockhash":"%064x",`+
				`"tx":[{"txid":"%064x","vin":[{"coinbase":"03a01f0c"}],"vout":[{"value":%s,"n":0,`+
				`"scriptPubKey":{"address":"bc1qminer"}}]}]},"error":null,"id":1}`, hash, 0xb10b, 0xc0, value)
		})
		source, err := NewRPCSource(node, RPCSourceConfig{TestBlocksWithoutProof: true})
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		_, err = source.Block(context.Background(), 870_001, func(Observation) error { return nil })
		return time.Since(started), err
	}
	if _, err := read("3.125"); err != nil {
		t.Fatalf("the control value was refused: %v", err)
	}
	for _, value := range []string{"1e-99999999", "1e99999999", "1e30000000", "1e100000000"} {
		took, err := read(value)
		if err == nil || !strings.Contains(err.Error(), "not a plain decimal") || len(err.Error()) > 500 ||
			took > 2*time.Second {
			t.Errorf("value %s: %s, %d-byte error %.200v; want a short refusal at once", value, took,
				len(fmt.Sprint(err)), err)
		}
	}
}

// A proven block's outputs come from its bytes, but a prevout's value is still the node's word: bounded the same way.
func TestAProvenBlocksPrevoutValueIsBoundedToo(t *testing.T) {
	parent, block := provenChain(t)
	node := newProvenNode(parent, block)
	node.blocks[block.hash()] = strings.Replace(block.blockAnswer(), `"value":0.00100000`, `"value":1e-99999999`, 1)
	started := time.Now()
	_, err := readBlock(provenSource(t, node, easyNetwork()), provenHeight)
	if err == nil || !strings.Contains(err.Error(), "not a plain decimal") || time.Since(started) > 2*time.Second {
		t.Fatalf("a prevout of 1e-99999999 = %.300v after %s, want a refusal at once", err, time.Since(started))
	}
}
