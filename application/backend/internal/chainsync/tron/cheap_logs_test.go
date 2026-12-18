package tron

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

const (
	listedToken byte = 0xaa // usdtContract, the token testDecoder lists
	router      byte = 0x66 // a contract that is not the token and moves it
	customer    byte = 0x11 // a watched deposit address
	payer       byte = 0x44
)

// java-tron's eth_blockNumber, eth_getLogs and eth_getBlockByNumber: the logs it holds cut at its head with no error, a
// query matching more than 10,000 refused whole, and a block's hash null past its head. tick moves the head one block
// after every call, as blocks arrive between calls.
type javaTronLogs struct {
	head  uint64
	tick  bool
	held  []jsonrpc.Log
	storm map[uint64]int // Transfer logs of the listed token a block holds beside held; only their count matters
	// The id of the block it holds at a height, where another fork's; testBlock's convention, the height, elsewhere.
	forks map[uint64]byte
	calls []string
	asked [][2]uint64
}

func (l *javaTronLogs) BlockHash(_ context.Context, number uint64) (string, error) {
	l.calls = append(l.calls, "eth_getBlockByNumber")
	head := l.head
	if l.tick {
		l.head++
	}
	if number > head {
		return "", fmt.Errorf("Tron JSON-RPC eth_getBlockByNumber %w", jsonrpc.ErrNoResult)
	}
	id, fork := l.forks[number]
	if !fork {
		id = byte(number)
	}
	return "0x" + hex.EncodeToString(rawHash(id)), nil
}

func (l *javaTronLogs) Head(context.Context) (uint64, error) {
	head := l.head
	l.calls = append(l.calls, "eth_blockNumber")
	if l.tick {
		l.head++
	}
	return head, nil
}

func (l *javaTronLogs) Logs(_ context.Context, from, to uint64, _ []string, _ string) ([]jsonrpc.Log, error) {
	l.calls = append(l.calls, "eth_getLogs")
	l.asked = append(l.asked, [2]uint64{from, to})
	to = min(to, l.head)
	if l.tick {
		l.head++
	}
	var answer []jsonrpc.Log
	matched := 0
	for number := from; number <= to; number++ {
		matched += l.storm[number]
	}
	for _, log := range l.held {
		if number, _ := log.Number(); number >= from && number <= to {
			answer = append(answer, log)
		}
	}
	if matched+len(answer) > 10_000 {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: %w: -32005 query returned more than 10000 results",
			jsonrpc.ErrTooManyResults)
	}
	return answer, nil
}

// The info java-tron keeps for a call that made the listed token pay the customer 1 token, and its log as eth_getLogs
// spells it. rawHash(seed) is also the topic word of rawAddress(seed).
func tokenPayment(txID byte, block int64, blockID byte) (*core.TransactionInfo, jsonrpc.Log) {
	topic, _ := hex.DecodeString(TRC20TransferTopic[2:])
	amount := new(big.Int).SetInt64(1_000_000).FillBytes(make([]byte, 32))
	info := &core.TransactionInfo{
		Id: rawHash(txID), Result: core.TransactionInfo_SUCESS, BlockNumber: block,
		Log: []*core.TransactionInfo_Log{{
			Address: rawAddress(listedToken)[1:], Topics: [][]byte{topic, rawHash(router), rawHash(customer)}, Data: amount,
		}},
	}
	return info, jsonrpc.Log{
		Address: "0x" + hex.EncodeToString(rawAddress(listedToken)[1:]),
		Topics: []string{TRC20TransferTopic, "0x" + hex.EncodeToString(rawHash(router)),
			"0x" + hex.EncodeToString(rawHash(customer))},
		Data: "0x" + hex.EncodeToString(amount), BlockNumber: fmt.Sprintf("0x%x", block),
		BlockHash: "0x" + hex.EncodeToString(rawHash(blockID)), TransactionHash: "0x" + hex.EncodeToString(rawHash(txID)),
	}
}

// A cheap source at the head the gRPC node named, watching the customer and the listed token.
func logsSource(t *testing.T, rpc interface {
	RPC
	RangeRPC
}, logs *javaTronLogs, observed uint64) *RPCSource {
	t.Helper()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	watched := Watched{Addresses: map[string]struct{}{base58Of(t, customer): {}},
		Contracts: []string{mustTestAddress(listedToken)}}
	source, err := NewRPCSource(rpc, RPCSourceConfig{Clock: func() time.Time { return now }, Cheap: &CheapReads{
		Cheap: func() bool { return true }, Ranges: rpc, Logs: logs, LogsSetting: "TRON_NODE_HTTP_URL",
		Watched: func(context.Context) (Watched, error) { return watched, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	source.heads = scan.Heads{Observed: scan.Head{Position: observed}}
	return source
}

func creditsCustomer(t *testing.T, envelope scan.BlockEnvelope[Observation]) bool {
	t.Helper()
	decoder, _, tokenID := testDecoder(t)
	for _, observation := range envelope.Observations {
		decoded, err := decoder.Decode(observation)
		if err != nil {
			t.Fatalf("decode %s: %v", observation.TxHash, err)
		}
		for _, event := range decoded.Events {
			for _, effect := range event.Effects {
				if effect.ChainAssetID == tokenID && effect.Address == base58Of(t, customer) && effect.Amount.String() == "1" {
					return true
				}
			}
		}
	}
	return false
}

func refusedAs(err error) string {
	if failure, ok := errors.AsType[*scan.ReadFailure](err); ok {
		return failure.Reason
	}
	return ""
}

// java-tron cuts eth_getLogs at its own head with no error. A transfer the token makes inside another contract's call
// shows only in a log, so a range past the logs node's head is never read as empty: it ends at that head.
func TestABlockPastTheLogsNodesHeadIsReadOnlyOnceItHoldsIt(t *testing.T) {
	for _, test := range []struct {
		name     string
		called   byte // the contract the transaction calls
		logsHead uint64
		tick     bool
	}{
		{"a router pays the customer, the logs node caught up", router, 7, false},
		{"a direct token transfer, the logs node a block behind", listedToken, 6, false},
		{"a router pays the customer, the logs node a block behind", router, 6, false},
		// Asked after the logs, the head would name a block the logs answer had not held.
		{"a router pays the customer, the logs node takes the block between two calls", router, 6, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			info, log := tokenPayment(0x31, 7, 7)
			rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
				blocks: map[int64]*api.BlockExtention{
					6: testBlock(6, 6, 5), 7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, test.called, 0, true)),
				},
				infos: map[int64][]*core.TransactionInfo{7: {info}},
			}}
			logs := &javaTronLogs{head: test.logsHead, tick: test.tick, held: []jsonrpc.Log{log}}
			source := logsSource(t, rpc, logs, 7)
			envelope, err := source.Block(context.Background(), 7)
			if test.logsHead < 7 {
				if refusedAs(err) != NodeLogsBehind || !slices.Equal(logs.calls, []string{"eth_blockNumber"}) {
					t.Fatalf("block 7 past the logs node's head %d read as %v after %v", test.logsHead, err, logs.calls)
				}
				logs.head = 7
				envelope, err = source.Block(context.Background(), 7)
			}
			if err != nil || !creditsCustomer(t, envelope) {
				t.Fatalf("block 7 read as %v with %d observations, want the customer's 1-token deposit", err,
					len(envelope.Observations))
			}
		})
	}
}

// Logs prove only the blocks they name. Past them a JSON-RPC node on another fork, or another network further ahead,
// answers no log for a transfer inside another contract's call, so the range waits until it holds the block read at
// the range's end; a log in that block proves the range by itself, at no further call.
func TestAnEmptyTailIsReadOnlyFromANodeHoldingTheBlockAtTheRangesEnd(t *testing.T) {
	for _, test := range []struct {
		name     string
		logsHead uint64
	}{
		{"the logs node is on another fork at block 7", 7},
		{"the logs node is on another network further ahead", 88_772_921},
	} {
		t.Run(test.name, func(t *testing.T) {
			info, log := tokenPayment(0x31, 7, 7)
			rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
				blocks: map[int64]*api.BlockExtention{
					6: testBlock(6, 6, 5), 7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, router, 0, true)),
				},
				infos: map[int64][]*core.TransactionInfo{7: {info}},
			}}
			logs := &javaTronLogs{head: test.logsHead, forks: map[uint64]byte{6: 0x66, 7: 0x77}}
			source := logsSource(t, rpc, logs, 7)
			for _, position := range []uint64{6, 7} {
				if envelope, err := source.Block(context.Background(), position); refusedAs(err) != NodeLogsUnmatched {
					t.Fatalf("block %d read as %v with %d observations, want %s", position, err,
						len(envelope.Observations), NodeLogsUnmatched)
				}
			}
			logs.forks, logs.held, logs.calls = nil, []jsonrpc.Log{log}, nil
			if envelope, err := source.Block(context.Background(), 7); err != nil || !creditsCustomer(t, envelope) {
				t.Fatalf("block 7 read as %v once the logs node held it", err)
			}
			if slices.Contains(logs.calls, "eth_getBlockByNumber") {
				t.Fatalf("a range whose last block holds a log asked %v", logs.calls)
			}
		})
	}
}

// A range ends at the logs node's head: the blocks past it are not served from that read, nor kept for later.
func TestARangeEndsAtTheLogsNodesHead(t *testing.T) {
	info, log := tokenPayment(0x31, 7, 7)
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{
			5: testBlock(5, 5, 4), 6: testBlock(6, 6, 5), 7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, router, 0, true)),
		},
		infos: map[int64][]*core.TransactionInfo{7: {info}},
	}}
	logs := &javaTronLogs{head: 6, held: []jsonrpc.Log{log}}
	source := logsSource(t, rpc, logs, 7)
	for _, position := range []uint64{5, 6} {
		if envelope, err := source.Block(context.Background(), position); err != nil || envelope.Position != position {
			t.Fatalf("block %d read as %v", position, err)
		}
	}
	if !slices.Equal(logs.asked, [][2]uint64{{5, 6}}) {
		t.Fatalf("eth_getLogs asked %v, want the range cut at the logs node's head 6", logs.asked)
	}
	if _, err := source.Block(context.Background(), 7); refusedAs(err) != NodeLogsBehind {
		t.Fatalf("block 7 read as %v while the logs node holds up to 6", err)
	}
	logs.head = 7
	if envelope, err := source.Block(context.Background(), 7); err != nil || !creditsCustomer(t, envelope) {
		t.Fatalf("block 7 read as %v once the logs node held it", err)
	}
}

// java-tron refuses a logs query matching more than 10,000 and never cuts it: the range halves until an answer fits. A
// fake java-tron over HTTP holds 1,001 Transfer logs a block, each in the block's one call to the listed token.
func TestATransferStormHalvesTheRangeThroughTheJSONRPCClient(t *testing.T) {
	blocks := map[int64]*api.BlockExtention{}
	for number := int64(7); number <= 40; number++ {
		blocks[number] = testBlock(number, byte(number), byte(number-1),
			contractCall(t, byte(0x80+number), payer, listedToken, 0, true))
	}
	var asked [][2]uint64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string
			Params []struct{ FromBlock, ToBlock string }
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.Method == "eth_blockNumber" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x28"}`))
			return
		}
		from, _ := strconv.ParseUint(strings.TrimPrefix(request.Params[0].FromBlock, "0x"), 16, 64)
		to, _ := strconv.ParseUint(strings.TrimPrefix(request.Params[0].ToBlock, "0x"), 16, 64)
		asked = append(asked, [2]uint64{from, to})
		if (to-from+1)*1_001 > 10_000 {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"query returned more ` +
				`than 10000 results","data":"{}"}}`))
			return
		}
		var logs []string
		for number := from; number <= to; number++ {
			log := fmt.Sprintf(`{"address":"0x%x","topics":["%s","0x%x","0x%x"],"data":"0x%x","blockNumber":"0x%x",`+
				`"blockHash":"0x%x","transactionHash":"0x%x","removed":false}`, rawAddress(listedToken)[1:],
				TRC20TransferTopic, rawHash(payer), rawHash(0x77), rawHash(1), number, rawHash(byte(number)),
				rawHash(byte(0x80+number)))
			logs = append(logs, strings.TrimSuffix(strings.Repeat(log+",", 1_001), ","))
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[` + strings.Join(logs, ",") + `]}`))
	}))
	defer node.Close()
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{blocks: blocks}}
	source := logsSource(t, rpc, &javaTronLogs{}, 40)
	source.cheap.Logs = jsonrpc.NewClient(node.URL, "TRON-PRO-API-KEY", "", nil)
	for position := uint64(7); position <= 11; position++ {
		if envelope, err := source.Block(context.Background(), position); err != nil || envelope.Position != position {
			t.Fatalf("block %d read as %v", position, err)
		}
	}
	if !slices.Equal(asked, [][2]uint64{{7, 25}, {7, 16}, {7, 11}}) {
		t.Fatalf("eth_getLogs asked %v", asked)
	}
}

// A JSON-RPC node that answers whatever it was given: its logs whole, and one hash for any block.
type answeredLogs struct {
	logs []jsonrpc.Log
	hash string
}

func (a answeredLogs) Head(context.Context) (uint64, error) { return 8, nil }

func (a answeredLogs) Logs(context.Context, uint64, uint64, []string, string) ([]jsonrpc.Log, error) {
	return a.logs, nil
}

func (a answeredLogs) BlockHash(context.Context, uint64) (string, error) { return a.hash, nil }

// A log or a range end the blocks read do not hold is named by what the check compared, as parsed: a provider's field
// may hold any text, such as its error page echoing the request's URL and the key in it.
func TestALogTheBlocksDoNotHoldIsNamedByWhatTheCheckComparedAlone(t *testing.T) {
	page := "Cannot POST /jsonrpc/SECRETKEY " + strings.Repeat("x", 1<<20)
	ours, other := hex.EncodeToString(rawHash(8)), hex.EncodeToString(rawHash(0x88))
	info, paid := tokenPayment(0x31, 7, 7)
	for _, test := range []struct {
		name, hash, named string
		log               func(*jsonrpc.Log) // nil: the answer holds no log
	}{
		{"the blocks hold the log", "0x" + ours, "", func(*jsonrpc.Log) {}},
		{"a page for its block number", "0x" + ours, "a log with an unreadable block number, block hash or transaction id",
			func(log *jsonrpc.Log) { log.BlockNumber = page }},
		{"a page for its block hash", "0x" + ours, "a log with an unreadable block number, block hash or transaction id",
			func(log *jsonrpc.Log) { log.BlockHash = page }},
		{"a page for its transaction", "0x" + ours, "a log with an unreadable block number, block hash or transaction id",
			func(log *jsonrpc.Log) { log.TransactionHash = page }},
		{"a removed log", "0x" + ours, "holds a removed log:", func(log *jsonrpc.Log) { log.Removed = true }},
		{"a block past the range", "0x" + ours, "holds a log of block 9:", func(log *jsonrpc.Log) { log.BlockNumber = "0x9" }},
		{"a token not asked for", "0x" + ours, "holds a log of a token it was not asked for:", func(log *jsonrpc.Log) {
			log.Address = "0x" + hex.EncodeToString(rawAddress(router)[1:])
		}},
		{"another fork's block", "0x" + ours, "holds a log of block 7 " + other + ", which the blocks read hold as " +
			hex.EncodeToString(rawHash(7)) + ":", func(log *jsonrpc.Log) { log.BlockHash = "0x" + other }},
		{"a transaction the block does not list", "0x" + ours, "holds a log of transaction " +
			hex.EncodeToString(rawHash(0x32)) + ", which block 7 does not list:",
			func(log *jsonrpc.Log) { log.TransactionHash = "0x" + hex.EncodeToString(rawHash(0x32)) }},
		{"a page for the range end's hash", page, "holds block 8 as an unreadable hash, and the blocks read hold " + ours,
			nil},
		{"another fork at the range's end", "0x" + other, "holds block 8 as " + other + ", and the blocks read hold " + ours,
			nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
				blocks: map[int64]*api.BlockExtention{
					7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, router, 0, true)), 8: testBlock(8, 8, 7),
				},
				infos: map[int64][]*core.TransactionInfo{7: {info}},
			}}
			answered := answeredLogs{hash: test.hash}
			if test.log != nil {
				log := paid
				test.log(&log)
				answered.logs = []jsonrpc.Log{log}
			}
			source := logsSource(t, rpc, &javaTronLogs{}, 8)
			source.cheap.Logs = answered
			envelope, err := source.Block(context.Background(), 7)
			if test.named == "" {
				if err != nil || !creditsCustomer(t, envelope) {
					t.Fatalf("block 7 read as %v, want the customer's deposit", err)
				}
				return
			}
			if refusedAs(err) != NodeLogsUnmatched || !strings.Contains(err.Error(), test.named) ||
				strings.Contains(err.Error(), "SECRETKEY") || len(err.Error()) > 512 {
				t.Fatalf("block 7 read as %q, %.600v; want %s naming %q and no word of the provider's", refusedAs(err),
					err, NodeLogsUnmatched, test.named)
			}
		})
	}
}

// Past the last block a logs answer names, the node's own block at the range's end proves the range. Unread, the range
// waits named: null, java-tron's answer from a pool's node behind, as logs_behind, and a provider that refuses the
// method as logs_unmatched, its words kept.
func TestAnUnreadRangeEndIsANamedWait(t *testing.T) {
	for _, test := range []struct{ answer, want string }{
		{`{"jsonrpc":"2.0","id":1,"result":null}`, NodeLogsBehind},
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"the method eth_getBlockByNumber does not exist"}}`,
			NodeLogsUnmatched},
	} {
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct{ Method string }
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil {
				t.Error(err)
			}
			switch request.Method {
			case "eth_blockNumber":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x8"}`))
			case "eth_getLogs":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			default:
				_, _ = w.Write([]byte(test.answer))
			}
		}))
		rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{
			7: testBlock(7, 7, 6), 8: testBlock(8, 8, 7)}}}
		source := logsSource(t, rpc, &javaTronLogs{}, 8)
		source.cheap.Logs = jsonrpc.NewClient(node.URL, "TRON-PRO-API-KEY", "", nil)
		_, err := source.Block(context.Background(), 7)
		node.Close()
		if refusedAs(err) != test.want || !strings.Contains(err.Error(), "eth_getBlockByNumber") {
			t.Errorf("%s read as %q: %v", test.answer, refusedAs(err), err)
		}
	}
}

// One block past 10,000 is read as a full read reads it, where the plan serves its infos; refused, it is named.
func TestABlockPastWhatOneLogsAnswerListsIsReadInFull(t *testing.T) {
	info, _ := tokenPayment(0x31, 7, 7)
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("infos refused %t", refused), func(t *testing.T) {
			rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
				blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6,
					contractCall(t, 0x31, payer, router, 0, true)), 8: testBlock(8, 8, 7)},
				infos: map[int64][]*core.TransactionInfo{7: {info}},
			}}
			if refused {
				rpc.err = errors.New("the Tron node's plan does not allow this call a second")
			}
			logs := &javaTronLogs{head: 40, storm: map[uint64]int{7: 10_001}}
			envelope, err := logsSource(t, rpc, logs, 8).Block(context.Background(), 7)
			if !slices.Equal(logs.asked, [][2]uint64{{7, 8}, {7, 7}}) {
				t.Fatalf("eth_getLogs asked %v, want the range halved to block 7 alone", logs.asked)
			}
			if refused {
				if refusedAs(err) != NodeLogsTooMany || !errors.Is(err, rpc.err) {
					t.Fatalf("block 7 with its infos refused read as %v", err)
				}
				return
			}
			if err != nil || !creditsCustomer(t, envelope) {
				t.Fatalf("block 7 read as %v, want the customer's deposit from the block's own infos", err)
			}
		})
	}
}
