package jsonrpc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/credits"
)

const transferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// TronGrid mainnet's answer to eth_getLogs for USDT over blocks 88671807-88671808, recorded 2026-12-08 (first three).
func TestARecordedAnswerReadsAsLogsOfTheBlockItNames(t *testing.T) {
	recorded, err := os.ReadFile("testdata/mainnet-getlogs-88671807-first3.json")
	if err != nil {
		t.Fatal(err)
	}
	var asked map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &asked)
		if r.Header.Get("TRON-PRO-API-KEY") != "key-1" {
			t.Errorf("the key header is %q", r.Header.Get("TRON-PRO-API-KEY"))
		}
		_, _ = w.Write(recorded)
	}))
	defer server.Close()

	logs, err := NewClient(server.URL+"/jsonrpc", "TRON-PRO-API-KEY", "key-1", nil).Logs(context.Background(),
		88671807, 88671808, []string{"0xa614f803b6fd780986a42c78ec9c7f77e6ded13c"}, transferTopic)
	if err != nil || len(logs) != 3 {
		t.Fatalf("logs = %d, %v", len(logs), err)
	}
	if number, err := logs[0].Number(); err != nil || number != 88671807 ||
		logs[0].BlockHash != "0x000000000549063fb6e68fe79469787775412035a12796afcd459335cd50f01f" ||
		len(logs[0].Topics) != 3 || logs[0].Removed {
		t.Fatalf("first log = %+v (%d, %v)", logs[0], number, err)
	}
	params := asked["params"].([]any)[0].(map[string]any)
	if asked["method"] != "eth_getLogs" || params["fromBlock"] != "0x549063f" || params["toBlock"] != "0x5490640" {
		t.Fatalf("asked %v", asked)
	}
}

// A 429's body names the plan: the pacer reads it, and a block's infos refused at 300 a second settle the plan cheap.
func TestARefusedCallIsReadByThePacer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("request credit rate exceeded the allowed_credit(300 credits/s), and the query server is " +
			"suspended for 5 s\n"))
	}))
	defer server.Close()
	pacer := credits.NewPacer()
	_, err := NewClient(server.URL, "TRON-PRO-API-KEY", "", pacer).Logs(context.Background(), 1, 2,
		[]string{"0xa614f803b6fd780986a42c78ec9c7f77e6ded13c"}, transferTopic)
	refusal, ok := credits.ParseRefusal(err)
	if !ok || refusal.Limit != 300 || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("a 429 read as %v (%+v)", err, refusal)
	}
	// 300 a second holds a 255-credit read: a burst, never a settlement.
	if refusal.SettlesCheap(credits.Cost(credits.LogsMethod)) {
		t.Fatal("a refused eth_getLogs settled the plan")
	}
}

func TestAJSONRPCErrorIsNoAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"query returned more than 10000 results"}}`))
	}))
	defer server.Close()
	if _, err := NewClient(server.URL, "", "", nil).Logs(context.Background(), 1, 2, nil, transferTopic); err == nil ||
		!strings.Contains(err.Error(), "more than 10000 results") {
		t.Fatalf("a JSON-RPC error read as %v", err)
	}
}
