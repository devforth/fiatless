package evm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

// Live heap above where it stood before read, sampled while it runs.
func liveHeapGrowth(read func()) uint64 {
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base := live[0].Value.Uint64()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				metrics.Read(live)
				peak.Store(max(peak.Load(), live[0].Value.Uint64()))
			}
		}
	}()
	read()
	close(stop)
	<-sampled
	return max(peak.Load(), base) - base
}

// 12 KiB of gzip listing 4,194,304 empty transactions held 1.7 GiB before any check refused the block (round 29,
// PROV-43). Each entry is now refused as it decodes: the first has no hash.
func TestAnEmptyTransactionListIsRefusedAtItsFirstEntry(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	header, err := fixture.header.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	const listed = 4 << 20
	var compressed bytes.Buffer
	zipper, _ := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	_, _ = fmt.Fprintf(zipper, `{"jsonrpc":"2.0","id":1,"result":{%s,"hash":"%s","transactions":[`,
		strings.TrimSuffix(strings.TrimPrefix(string(header), "{"), "}"), fixture.block.Hash().Hex())
	_, _ = io.WriteString(zipper, strings.Repeat("{},", listed-1)+"{}]}}")
	_ = zipper.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()
	client, err := ethclient.NewRestrictedEthereumClient(server.URL, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var readErr error
	grew := liveHeapGrowth(func() {
		_, readErr = (&RPCSource{}).readRawBlock(context.Background(), client.Client().Client(), 50)
	})
	if readErr == nil || !strings.Contains(readErr.Error(), "transaction 0: zero transaction hash") {
		t.Fatalf("a list of %d empty entries = %v, want its first refused", listed, readErr)
	}
	// The answer itself, 12 MiB inflated, is held whole by go-ethereum; its entries no longer multiply it.
	if grew > 128<<20 {
		t.Fatalf("%d KiB on the wire held %d MiB of live heap", compressed.Len()>>10, grew>>20)
	}
	t.Logf("%d KiB of gzip, %d empty entries: refused at the first, live heap +%d MiB",
		compressed.Len()>>10, listed, grew>>20)
}

// A repeated key keeps its last list, as the plain slice it replaced did: entries never add up across lists.
func TestARepeatedTransactionListKeepsTheLast(t *testing.T) {
	var body struct {
		Transactions rpcTransactions `json:"transactions"`
	}
	entry := func(seed string) string {
		return `{"hash":"0x` + strings.Repeat(seed, 64) + `","from":"0x` + strings.Repeat("a", 40) +
			`","value":"0x0","v":"0x1b"}`
	}
	raw := `{"transactions":[` + entry("1") + `,` + entry("2") + `],"transactions":[` + entry("3") + `]}`
	if err := json.Unmarshal([]byte(raw), &body); err != nil || len(body.Transactions) != 1 ||
		body.Transactions[0].Hash.Hex() != "0x"+strings.Repeat("3", 64) {
		t.Fatalf("a repeated transaction list = %d entries, %v; want the last list alone", len(body.Transactions), err)
	}
}

type panickingReceipts struct{ *rawFakeRPC }

func (p panickingReceipts) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == "eth_getTransactionReceipt" {
		panic("index out of range [256] with length 256")
	}
	return p.rawFakeRPC.CallContext(ctx, result, method, args...)
}

// Receipts read one at a time run on worker goroutines, past the task's recover (CC-50): a panic reading one fails
// that block's read, never the process.
func TestAPanicReadingOneReceiptFailsTheBlockNotTheProcess(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	rpc.errs["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = methodMissing("eth_getBlockReceipts")
	_, err := sourceWith(t, panickingReceipts{rpc}, fixture.chainID, nil).Block(context.Background(), 50)
	if err == nil || !strings.Contains(err.Error(), "panicked: index out of range") {
		t.Fatalf("a receipt read that panics = %v, want that block's read failed by name", err)
	}
}

// An answer past the client's ceiling is a named wait the runbook gives a door for, not a bare read failure.
func TestAnAnswerPastTheCeilingIsANamedWait(t *testing.T) {
	tooLarge := fmt.Errorf("decode: %w: more than %d bytes", httpclient.ErrResponseTooLarge, ethclient.MaxAnswerBytes)
	for _, method := range []string{"eth_getBlockByNumber 0x32", "eth_getBlockReceipts"} {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		if method == "eth_getBlockReceipts" {
			method += " " + fixture.block.Hash().Hex()
		}
		rpc.errs[method] = tooLarge
		_, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
		requireReadFailure(t, err, NodeResponseTooLarge)
	}
}
