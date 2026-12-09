package runtime_test

import (
	"bytes"
	"context"
	"database/sql"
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

	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
)

// The fake rippled, except that it streams ledger position's transactions as it renders them, so the test holds no
// copy of the answer; counts what it sent.
type hostileRippled struct {
	*fakeRippled
	position     uint64
	transactions int
	transaction  func(index int) string
	sent         atomic.Int64
}

func (h *hostileRippled) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}
	var envelope struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Method != "ledger" || len(envelope.Params) != 1 ||
		envelope.Params[0]["transactions"] != true || envelope.Params[0]["ledger_index"] != float64(h.position) {
		request.Body = io.NopCloser(bytes.NewReader(body))
		h.fakeRippled.ServeHTTP(writer, request)
		return
	}
	h.mu.Lock()
	ledger := h.ledgers[h.position]
	h.mu.Unlock()
	write := func(part string) {
		written, _ := io.WriteString(writer, part)
		h.sent.Add(int64(written))
	}
	writer.Header().Set("Content-Type", "application/json")
	write(fmt.Sprintf(`{"result":{"ledger":{"close_time":%d,"closed":true,"ledger_hash":%q,"ledger_index":"%d",`+
		`"parent_hash":%q,"transaction_hash":%q,"transactions":[`, time.Now().Add(-time.Minute).Unix()-rippleEpochOffset,
		ledger.hash, h.position, ledger.parentHash, transactionTree(h.transactions)))
	for index := range h.transactions {
		if request.Context().Err() != nil {
			return
		}
		if index > 0 {
			write(",")
		}
		write(h.transaction(index))
	}
	write(fmt.Sprintf(`]},"ledger_hash":%q,"ledger_index":%d,"status":"success","validated":true}}`,
		ledger.hash, h.position))
}

// The peak live heap above the base while read runs.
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

// N-01 (round 30 sec-node): a validated-looking ledger of 200 transactions of 5,000 balance changes each was read
// whole, about 150 MiB kept as 231 MiB of heap. Its weight, 1,000,200, is under the shared runtime's default budget, so
// only the XRPL source's own budget reaching the scanner refuses it: by XRPL's name, never skipped, with the heap
// bounded by that budget and the rest of the answer unread.
func TestAHostileLedgerIsRefusedByNameInHeapItsBudgetBounds(t *testing.T) {
	testutil.Budget(t)
	const transactions, accounts = 200, 5000
	var nodes strings.Builder
	var payer, payee string
	for index := range accounts {
		accountID := make([]byte, 20)
		accountID[16], accountID[17], accountID[18], accountID[19] = 0x5e, byte(index>>16), byte(index>>8), byte(index)
		account, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
		if err != nil {
			t.Fatal(err)
		}
		switch index {
		case 0:
			payer = account
		case 1:
			payee = account
		}
		if index > 0 {
			nodes.WriteByte(',')
		}
		fmt.Fprintf(&nodes, `{"ModifiedNode":{"LedgerEntryType":"AccountRoot","FinalFields":{"Account":%q,`+
			`"Balance":"%d"},"PreviousFields":{"Balance":"1"}}}`, account, 2+index)
	}
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &hostileRippled{fakeRippled: newFakeRippled(), position: 101, transactions: transactions,
		transaction: func(index int) string {
			return fmt.Sprintf(`{"Account":%q,"Destination":%q,"Fee":"12","TransactionType":"Payment",`+
				`"hash":"%064X","metaData":{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS",`+
				`"AffectedNodes":[%s]}}`, payer, payee, index+1, index, nodes.String())
		}}
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	bundle, err := xrplruntime.New(db, chainxrpl.SourceConfig{URL: server.URL, Client: server.Client()},
		xrplruntime.Network{BlockchainID: blockchainID, Reference: xrplruntime.TestnetReference},
		testConfig("xrpl-hostile-ledger"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.set(101, fakeLedger{hash: nodeHash(101), parentHash: nodeHash(100)})
	live := tasksByName(t, bundle, blockchainID)["canonical-xrpl-live"]
	var runErr error
	started := time.Now()
	grew := liveHeapGrowth(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		runErr = live(ctx)
	})
	took := time.Since(started)
	var lastError sql.NullString
	var next int64
	if err := db.Raw(`SELECT last_error, next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, chainxrpl.Stream).Row().Scan(&lastError, &next); err != nil {
		t.Fatal(err)
	}
	whole := int64(transactions) * int64(len(node.transaction(0)))
	t.Logf("a ledger of %d transactions of %d balance changes (%d MiB): node sent %d MiB in %s; live heap +%d MiB; "+
		"last_error %q; %v", transactions, accounts, whole>>20, node.sent.Load()>>20, took.Round(time.Millisecond),
		grew>>20, lastError.String, runErr)
	if runErr == nil || lastError.String != chainxrpl.LedgerTooLarge || next != 101 {
		t.Fatalf("last_error %q, next_position %d, run %v: want ledger 101 refused as %s and never skipped",
			lastError.String, next, runErr, chainxrpl.LedgerTooLarge)
	}
	if limit := uint64(160 << 20); grew > limit {
		t.Errorf("the live heap grew %d MiB, past %d MiB: what the read keeps is not bounded by its budget",
			grew>>20, limit>>20)
	}
	if node.sent.Load() > whole/2 {
		t.Errorf("the node sent %d of the ledger's %d MiB: the read went on past the budget", node.sent.Load()>>20,
			whole>>20)
	}
}
