package jsonrpc

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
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

// java-tron's -32005 is a query matching more than 10,000 logs, refused whole; any other code is no answer.
func TestAJSONRPCErrorIsNoAnswer(t *testing.T) {
	for _, test := range []struct {
		answer  string
		tooMany bool
	}{
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"query returned more than 10000 results","data":"{}"}}`,
			true},
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid block range params","data":"{}"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"exceed max block range: 5000","data":"{}"}}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(test.answer))
		}))
		logs, err := NewClient(server.URL, "", "", nil).Logs(context.Background(), 1, 2, nil, transferTopic)
		server.Close()
		if err == nil || logs != nil || errors.Is(err, ErrTooManyResults) != test.tooMany {
			t.Errorf("%s read as %v", test.answer, err)
		}
	}
}

// java-tron answers at most 10,000 logs: an answer listing more is refused before the rest decode, however small its
// rows, since a body of empty ones decodes into gigabytes.
func TestAnAnswerListingMoreLogsThanJavaTronIsRefusedBeforeItDecodes(t *testing.T) {
	recorded, err := os.ReadFile("testdata/mainnet-getlogs-88671807-first3.json")
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ Result []json.RawMessage }
	if err := json.Unmarshal(recorded, &answer); err != nil || len(answer.Result) != 3 {
		t.Fatalf("recorded logs = %d, %v", len(answer.Result), err)
	}
	rows := func(count int, row string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"result":[` + strings.TrimSuffix(strings.Repeat(row+",", count), ",") +
			`]}`)
	}
	for _, test := range []struct {
		name string
		body []byte
		logs int
	}{
		{"10,000 recorded logs", rows(10_000, string(answer.Result[0])), 10_000},
		{"10,001 recorded logs", rows(10_001, string(answer.Result[0])), 0},
		{"8 MiB of empty logs", rows(8<<20/3, "{}"), 0},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(test.body)
		}))
		logs, err := NewClient(server.URL, "", "", nil).Logs(context.Background(), 1, 10, nil, transferTopic)
		server.Close()
		if len(logs) != test.logs || (test.logs == 0) != errors.Is(err, httpclient.ErrTooManyRows) {
			t.Errorf("%s read as %d logs, %v", test.name, len(logs), err)
		}
	}
}

// A TVM log carries at most four topics: a log listing a fifth is refused before the rest decode, and null is none.
func TestALogListingMoreTopicsThanTheTVMEmitsIsRefused(t *testing.T) {
	topic := `"` + transferTopic + `"`
	for _, test := range []struct {
		name, topics string
		decoded      int
	}{
		{"four topics", "[" + strings.Repeat(topic+",", 3) + topic + "]", 4},
		{"no topics", "null", 0},
		{"five topics", "[" + strings.Repeat(topic+",", 4) + topic + "]", -1},
		{"a million empty topics", "[" + strings.Repeat(`"",`, 1<<20) + `""]`, -1},
	} {
		body := `{"jsonrpc":"2.0","id":1,"result":[{"address":"0xa614f803b6fd780986a42c78ec9c7f77e6ded13c","topics":` +
			test.topics + `,"blockNumber":"0x1"}]}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		logs, err := NewClient(server.URL, "", "", nil).Logs(context.Background(), 1, 1, nil, transferTopic)
		server.Close()
		if test.decoded < 0 {
			if err == nil || !errors.Is(err, httpclient.ErrTooManyRows) || logs != nil {
				t.Errorf("%s read as %d logs, %v", test.name, len(logs), err)
			}
			continue
		}
		if err != nil || len(logs) != 1 || len(logs[0].Topics) != test.decoded {
			t.Errorf("%s read as %+v, %v", test.name, logs, err)
		}
	}
}

// A gzip answer would be inflated before any ceiling: the client asks for none, so one sent anyway is not JSON-RPC.
func TestTheClientAsksForAnAnswerUncompressed(t *testing.T) {
	plain := []byte(`{"jsonrpc":"2.0","id":1,"result":[` + strings.TrimSuffix(strings.Repeat("{},", 1<<20/3), ",") + `]}`)
	var zipped bytes.Buffer
	writer := gzip.NewWriter(&zipped)
	if _, err := writer.Write(plain); err != nil || writer.Close() != nil {
		t.Fatal(err)
	}
	asked := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(zipped.Bytes())
	}))
	defer server.Close()
	logs, err := NewClient(server.URL, "", "", nil).Logs(context.Background(), 1, 10, nil, transferTopic)
	if asked != "identity" || err == nil || logs != nil || errors.Is(err, httpclient.ErrTooManyRows) {
		t.Fatalf("asked for Accept-Encoding %q; a gzip answer read as %d logs, %v", asked, len(logs), err)
	}
}

// TronGrid mainnet's keyless answer to eth_blockNumber, recorded 2026-12-10.
const recordedHead = `{"jsonrpc":"2.0","id":1,"result":"0x54a2e87"}`

func TestTheNodesHeadIsTheBlockNumberItAnswers(t *testing.T) {
	var asked map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &asked)
		_, _ = w.Write([]byte(recordedHead))
	}))
	defer server.Close()
	head, err := NewClient(server.URL, "", "", nil).Head(context.Background())
	if err != nil || head != 88747655 {
		t.Fatalf("head = %d, %v", head, err)
	}
	if params, ok := asked["params"].([]any); asked["method"] != "eth_blockNumber" || !ok || len(params) != 0 {
		t.Fatalf("asked %v", asked)
	}
	// A string that is no number is named by why alone: a provider's page may echo the request's URL.
	for result, refusal := range map[string]string{
		`5`: "answered no block number", `[]`: "answered no block number",
		`"0x"`: "answered no hex block number: invalid syntax", `"0xzz"`: "answered no hex block number: invalid syntax",
		`"0x10000000000000000"`:            "answered no hex block number: value out of range",
		`"Cannot POST /jsonrpc/SECRETKEY"`: "answered no hex block number: invalid syntax",
		`null`:                             ErrNoResult.Error(),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		}))
		if head, err := NewClient(server.URL, "", "", nil).Head(context.Background()); err == nil ||
			!strings.Contains(err.Error(), refusal) || strings.Contains(err.Error(), "SECRETKEY") {
			t.Errorf("a head answered as %s read as %d, %v; want %q", result, head, err, refusal)
		}
		server.Close()
	}
}

// Nile TronGrid's answer to eth_getBlockByNumber(73577654, false), recorded 2026-12-14: its hash is the block's id, the
// one /wallet/getblockbynum names 000000000462b4b6...2c92.
func TestABlocksHashIsTheIDTheNodeHoldsAtItsNumber(t *testing.T) {
	recorded, err := os.ReadFile("testdata/nile-getblockbynumber-73577654.json")
	if err != nil {
		t.Fatal(err)
	}
	var asked map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &asked)
		_, _ = w.Write(recorded)
	}))
	defer server.Close()
	hash, err := NewClient(server.URL, "", "", nil).BlockHash(context.Background(), 73577654)
	if err != nil || hash != "0x000000000462b4b68fd3ef6eba6ee2c58f209a20e5f580118e312935ded12c92" {
		t.Fatalf("hash = %q, %v", hash, err)
	}
	if params, ok := asked["params"].([]any); asked["method"] != "eth_getBlockByNumber" || !ok || len(params) != 2 ||
		params[0] != "0x462b4b6" || params[1] != false {
		t.Fatalf("asked %v", asked)
	}
	// A block the node does not hold is null: no hash to compare, and its reader names a node behind.
	for _, result := range []string{`null`, `"0x462b4b6"`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		}))
		hash, err := NewClient(server.URL, "", "", nil).BlockHash(context.Background(), 73577654)
		if err == nil || errors.Is(err, ErrNoResult) != (result == `null`) {
			t.Errorf("a block answered as %s read as %q, %v", result, hash, err)
		}
		server.Close()
	}
}

// java-tron's own limiter answers 200 with {"Error": "<its words>"}: they reach the pacer as a 429's do, bounded.
func TestARefusalAnsweredWithStatus200ReachesThePacer(t *testing.T) {
	words := "request credit rate exceeded the allowed_credit(300 credits/s), and the query server is suspended for 5 s"
	for _, body := range []string{`{"Error":"` + words + `"}`,
		`{"jsonrpc":"2.0","id":1,"error":"` + words + strings.Repeat(" ", 512) + `past the bound"}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		pacer := credits.NewPacer()
		_, err := NewClient(server.URL, "", "", pacer).Head(context.Background())
		server.Close()
		refusal, ok := credits.ParseRefusal(err)
		if !ok || refusal.Limit != 300 || refusal.Suspended != 5*time.Second || strings.Contains(err.Error(), "past") {
			t.Errorf("%.80s... read as %v (%+v)", body, err, refusal)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		if held := pacer.Wait(ctx, credits.HeadMethod); !errors.Is(held, context.DeadlineExceeded) {
			t.Errorf("the call after the refusal was not held: %v", held)
		}
		cancel()
	}
}

// A provider's page or message may echo the node's URL and the key in it: a refusal names what the pacer reads, in its
// own words, and nothing of the node's.
func TestARefusalNeverEchoesTheNodesWords(t *testing.T) {
	words := "SECRETKEY: The user exceeds the frequency limit(500), and the query server is suspended for 30 s"
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{"a 429", http.StatusTooManyRequests, words + " /jsonrpc/SECRETKEY"},
		{"a 200 refusal", http.StatusOK, `{"Error":"` + words + `"}`},
		{"a JSON-RPC error", http.StatusOK, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"` + words +
			`","data":"SECRETKEY daily"}}`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.body))
		}))
		_, err := NewClient(server.URL, "", "", nil).Head(context.Background())
		server.Close()
		refusal, ok := credits.ParseRefusal(err)
		if err == nil || strings.Contains(err.Error(), "SECRETKEY") || !ok ||
			refusal != (credits.Refusal{Limit: 500, Suspended: 30 * time.Second}) {
			t.Errorf("%s read as %v (%+v)", test.name, err, refusal)
		}
	}
	// Only as much is read as always was: a limit or a spent day past the cut is never believed.
	filler := strings.Repeat("x", 1024)
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{"a 503 page", http.StatusServiceUnavailable, filler + " daily"},
		{"a 200 refusal", http.StatusOK, `{"Error":"` + filler[:512] + ` daily"}`},
		{"a JSON-RPC error", http.StatusOK, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"` + filler[:512] +
			` frequency limit(300)"}}`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.body))
		}))
		_, err := NewClient(server.URL, "", "", nil).Head(context.Background())
		server.Close()
		if refusal, ok := credits.ParseRefusal(err); err == nil || ok {
			t.Errorf("%s past the cut read as %v (%+v)", test.name, err, refusal)
		}
	}
}

// Keyless TronGrid allows 300 credits a second: the head read, 80 credits, is sent within it.
func TestAKeylessPlanSendsTheHeadRead(t *testing.T) {
	sent := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent++
		_, _ = w.Write([]byte(recordedHead))
	}))
	defer server.Close()
	pacer := credits.NewPacer()
	pacer.SetPlan(true, 300)
	if _, err := NewClient(server.URL, "", "", pacer).Head(context.Background()); err != nil || sent != 1 {
		t.Fatalf("a keyless plan's head read: %v, %d sent", err, sent)
	}
}
