package runtime_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
)

// Serves slot head+1 as transactions of the same accounts, each moving lamports on all of them; counts what it sent.
type hostileNode struct {
	genesis      solanago.Hash
	head         atomic.Uint64
	transactions int
	transaction  func(index int) string
	sent         atomic.Int64
}

func hostileHash(slot uint64) solanago.Hash {
	var hash solanago.Hash
	hash[0] = 0x4b
	binary.BigEndian.PutUint64(hash[24:], slot)
	return hash
}

func (n *hostileNode) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	var asked struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&asked); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	head := n.head.Load()
	write := func(part string) {
		written, _ := fmt.Fprint(w, part)
		n.sent.Add(int64(written))
	}
	header := func(slot uint64) string {
		return fmt.Sprintf(`"blockHeight":%d,"blockTime":1767225600,"blockhash":%q,"parentSlot":%d,`+
			`"previousBlockhash":%q`, slot, hostileHash(slot), slot-1, hostileHash(slot-1))
	}
	w.Header().Set("Content-Type", "application/json")
	switch asked.Method {
	case "getGenesisHash":
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%q}`, asked.ID, n.genesis))
	case "getLatestBlockhash":
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"context":{"slot":%d},"value":{"blockhash":%q,`+
			`"lastValidBlockHeight":%d}}}`, asked.ID, head, hostileHash(head), head+150))
	case "getBlock":
		slot, _ := strconv.ParseUint(string(asked.Params[0]), 10, 64)
		if !strings.Contains(string(asked.Params[1]), `"accounts"`) {
			write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{%s}}`, asked.ID, header(slot)))
			return
		}
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{%s,"transactions":[`, asked.ID, header(slot)))
		for index := range n.transactions {
			if request.Context().Err() != nil {
				return
			}
			if index > 0 {
				write(",")
			}
			write(n.transaction(index))
		}
		write(`]}}`)
	default:
		http.Error(w, "unexpected "+asked.Method, http.StatusBadRequest)
	}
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

// N-01 (round 30 sec-node): the step's read kept every decoded transaction of a block, and a 122 MiB block took 184
// MiB of heap: a node's answer of any size became the scanner's. A finalized-looking block of 5 million balance
// changes is now refused by name once a read keeps the source's foreground budget, the heap bounded by that budget,
// not the block, and the rest of the answer is never read.
func TestAHostileBlockIsRefusedByNameInHeapItsBudgetBounds(t *testing.T) {
	testutil.Budget(t)
	const transactions, accounts = 1000, 5000
	var entries, pre, post strings.Builder
	for index := range accounts {
		if index > 0 {
			entries.WriteByte(',')
			pre.WriteByte(',')
			post.WriteByte(',')
		}
		var raw [32]byte
		binary.BigEndian.PutUint64(raw[24:], uint64(index+1))
		raw[0] = 0x5e
		fmt.Fprintf(&entries, `{"pubkey":%q,"signer":%t,"source":"transaction","writable":true}`,
			solanago.PublicKeyFromBytes(raw[:]), index == 0)
		pre.WriteString("1000000")
		post.WriteString("1000001")
	}
	node := &hostileNode{genesis: clusterGenesis(t, solanaruntime.DevnetReference), transactions: transactions,
		transaction: func(index int) string {
			var signature [64]byte
			binary.BigEndian.PutUint64(signature[56:], uint64(index+1))
			signature[0] = 0x77
			return fmt.Sprintf(`{"meta":{"err":null,"fee":0,"postBalances":[%s],"postTokenBalances":[],`+
				`"preBalances":[%s],"preTokenBalances":[],"status":{"Ok":null}},"transaction":{"accountKeys":[%s],`+
				`"signatures":[%q]},"version":0}`, post.String(), pre.String(), entries.String(),
				solanago.SignatureFromBytes(signature[:]))
		}}
	const anchor = 467_234_496
	node.head.Store(anchor)
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	bundle, err := solanaruntime.New(db, solanaclient.NewRPC(server.URL, 0), solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-hostile-block"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.head.Store(anchor + 1)
	node.sent.Store(0)
	live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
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
		blockchainID, chainsolana.Stream).Row().Scan(&lastError, &next); err != nil {
		t.Fatal(err)
	}
	whole := int64(transactions) * int64(len(node.transaction(0)))
	t.Logf("a block of %d transactions of %d balance changes (%d MiB): node sent %d MiB in %s; live heap +%d MiB; "+
		"last_error %q; %v", transactions, accounts, whole>>20, node.sent.Load()>>20, took.Round(time.Millisecond),
		grew>>20, lastError.String, runErr)
	if runErr == nil || lastError.String != chainsolana.NodeResponseTooLarge || next != anchor+1 {
		t.Fatalf("last_error %q, next_position %d, run %v: want the block refused as %s and never skipped",
			lastError.String, next, runErr, chainsolana.NodeResponseTooLarge)
	}
	// About 190 bytes an effect for the budget's million; the rest of the answer is never read.
	if limit := uint64(320 << 20); grew > limit {
		t.Errorf("the live heap grew %d MiB, past %d MiB: what the read keeps is not bounded by its budget",
			grew>>20, limit>>20)
	}
	if node.sent.Load() > whole/3 {
		t.Errorf("the node sent %d of the block's %d MiB: the read went on past the budget", node.sent.Load()>>20,
			whole>>20)
	}
}
