package xrpl

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// The most the live heap grew above where it stood while read ran.
func heapGrowth(read func()) uint64 {
	// What each collection marked, collecting at every hundredth more: garbage a busy host sweeps late never counts.
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base, peak := live[0].Value.Uint64(), new(atomic.Uint64)
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				metrics.Read(sample)
				peak.Store(max(peak.Load(), sample[0].Value.Uint64()))
			}
		}
	}()
	read()
	close(stop)
	<-sampled
	return peak.Load() - min(peak.Load(), base)
}

func emptyAffectedNodes(count int) string {
	nodes := strings.TrimSuffix(strings.Repeat(`{},`, count), ",")
	return fmt.Sprintf(`{"Account":%q,"Fee":"12","TransactionType":"AccountSet","hash":%q,`+
		`"metaData":{"TransactionIndex":0,"TransactionResult":"tesSUCCESS","AffectedNodes":[%s]}}`,
		senderAddress, testHash(9), nodes)
}

func answerOf(transaction string) []byte {
	return ledgerAnswer(testBlockHeader(), []json.RawMessage{json.RawMessage(transaction)})
}

func readOne(answer []byte) error {
	source := &Source{maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
		maxTransactions: maxLedgerTransactions}
	_, err := source.readLedger(bytes.NewReader(answer), testBlockHeader().Position,
		func(Observation) error { return nil })
	return err
}

// Round 29: a 16 MiB transaction of empty AffectedNodes held 962 MiB decoded. Entries are decoded one at a time and
// only balances kept, and past any metadata's count the ledger is refused by name.
func TestAffectedNodesPastAnyMetadataAreRefusedByNameInBoundedMemory(t *testing.T) {
	if err := readOne(answerOf(emptyAffectedNodes(maxReadAffectedNodes))); err != nil {
		t.Fatalf("%d entries, the most any metadata holds = %v, want read", maxReadAffectedNodes, err)
	}
	if err := readOne(answerOf(emptyAffectedNodes(maxReadAffectedNodes + 1))); !errors.Is(err, errTooManyAffectedNodes) {
		t.Fatalf("one entry more = %v, want refused", err)
	}
	for _, mib := range []int{16, 60} {
		answer := answerOf(emptyAffectedNodes(mib << 20 / 3))
		var err error
		grown := heapGrowth(func() { err = readOne(answer) })
		var named *scan.ReadFailure
		if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge {
			t.Fatalf("a %d MiB transaction of empty entries = %v, want the named wait", mib, err)
		}
		// Reading holds the transaction's bytes in the decoder's buffer, never what they would decode to.
		if limit := uint64(4 * len(answer)); grown > limit {
			t.Fatalf("a %d MiB transaction grew the heap %d MiB, past %d MiB", mib, grown>>20, limit>>20)
		}
		t.Logf("%d MiB transaction: heap grew %d MiB", mib, grown>>20)
	}
}

// A repeated AffectedNodes key would add a second capped list to the first; rippled never repeats a key.
func TestAffectedNodesListedTwiceAreRefused(t *testing.T) {
	once := emptyAffectedNodes(maxReadAffectedNodes)
	if err := readOne(answerOf(once)); err != nil {
		t.Fatalf("one list = %v, want read", err)
	}
	twice := strings.Replace(once, `"AffectedNodes":[`, `"AffectedNodes":[],"AffectedNodes":[`, 1)
	if err := readOne(answerOf(twice)); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("two lists = %v, want refused", err)
	}
}

// Round 29: 16 KiB of gzip inflated to 16 MiB inside the transport, past what the ceilings counted.
func TestTheSourceAsksTheNodeForNoCompressionAndInflatesNone(t *testing.T) {
	var compressed bytes.Buffer
	zipper, _ := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	header := testBlockHeader()
	_, _ = zipper.Write(ledgerAnswer(header, []json.RawMessage{json.RawMessage(emptyAffectedNodes(16 << 20 / 3))}))
	_ = zipper.Close()
	var asked atomic.Value
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(node.Close)
	source, err := NewSource(SourceConfig{URL: node.URL, Client: node.Client()})
	if err != nil {
		t.Fatal(err)
	}
	var readErr error
	grown := heapGrowth(func() {
		_, readErr = source.Block(context.Background(), header.Position, func(Observation) error { return nil })
	})
	if asked.Load() != "identity" || readErr == nil || grown > 4<<20 {
		t.Fatalf("asked for %q; a gzip body anyway = %v and grew the heap %d KiB, want refused uninflated",
			asked.Load(), readErr, grown>>10)
	}
}

// Round 29: a 4,194,304-digit Fee took 25 s to parse; no more digits than the supply's are parsed at all.
func TestALongDropsStringIsRefusedBeforeItIsParsed(t *testing.T) {
	if _, err := parseDrops("fee", maxDrops.String()); err != nil {
		t.Fatalf("the total supply = %v, want read", err)
	}
	started := time.Now()
	_, err := parseDrops("fee", "1"+strings.Repeat("7", 4<<20))
	if !errors.Is(err, ErrInvalidObservation) || time.Since(started) > time.Second {
		t.Fatalf("4 MiB of digits = %v after %s, want refused at once", err, time.Since(started))
	}
}
