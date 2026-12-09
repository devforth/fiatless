package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// A node over JSON-RPC that serves fakeRPC's chain and lets getBlock through allowed times a window, as
// api.devnet.solana.com does (6 per 10 s): past it a 429 with Retry-After to the window's end, and the refused call
// counts against the window too.
type cappedNode struct {
	chain   *fakeRPC
	window  time.Duration
	allowed int

	mu          sync.Mutex
	opened      time.Time
	used        int
	refusedAt   time.Time
	pauseEnds   time.Time
	served      atomic.Int64
	refused     atomic.Int64
	insidePause atomic.Int64
}

func (n *cappedNode) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	var asked struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&asked); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	slot := func(index int) uint64 {
		value, _ := strconv.ParseUint(string(asked.Params[index]), 10, 64)
		return value
	}
	var result any
	n.mu.Lock()
	switch asked.Method {
	case "getGenesisHash":
		result = n.chain.genesis.String()
	case "getLatestBlockhash":
		result, _ = n.chain.GetLatestBlockhash(request.Context(), "")
	case "getBlocks":
		end := n.chain.slot
		if len(asked.Params) > 1 && string(asked.Params[1])[0] != '{' {
			end = slot(1)
		}
		blocks, _ := n.chain.GetBlocks(request.Context(), slot(0), &end, "")
		result = blocks
	case "getBlock":
		now := time.Now()
		// Sent more than a moment after the refusal was answered, inside the pause it announced.
		if now.Before(n.pauseEnds) && now.Sub(n.refusedAt) > 200*time.Millisecond {
			n.insidePause.Add(1)
		}
		if now.Sub(n.opened) >= n.window {
			n.opened, n.used = now, 0
		}
		if n.used++; n.used > n.allowed {
			wait := int(math.Ceil(n.opened.Add(n.window).Sub(now).Seconds()))
			n.refusedAt, n.pauseEnds = now, now.Add(time.Duration(wait)*time.Second)
			n.mu.Unlock()
			n.refused.Add(1)
			w.Header().Set("Retry-After", strconv.Itoa(wait))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":429,"message":"Too many requests for a `+
				`specific RPC call"}}`, asked.ID)
			return
		}
		block, err := n.chain.GetBlockWithOpts(request.Context(), slot(0), nil)
		if err == nil {
			// As Agave renders a read with transactions: one list, [] for a block of none.
			if block.Transactions == nil && len(asked.Params) > 1 && bytes.Contains(asked.Params[1], []byte(`"accounts"`)) {
				block.Transactions = []solanarpc.TransactionWithMeta{}
			}
			result = block
		}
		n.served.Add(1)
	default:
		n.mu.Unlock()
		http.Error(w, "unexpected "+asked.Method, http.StatusBadRequest)
		return
	}
	n.mu.Unlock()
	answer, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": asked.ID, "result": result})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(answer)
}

// D2 (nile2, 2026-11-17): under api.devnet.solana.com's getBlock cap the scanner made no clean cycle in about 240 and
// advanced 52 slots in 22 minutes: its head read queued behind the 8-deep prefetch or was refused, the client retried
// inside the node's Retry-After, and any refusal failed the cycle. Through the real client at a rate above the cap, it
// now reaches the head with every cycle clean and never calls inside a pause the node announced.
func TestTheScannerKeepsPaceUnderAPerMethodCapAndHonoursRetryAfter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	chain := &fakeRPC{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(100, 99)},
	}
	node := &cappedNode{chain: chain, window: time.Second, allowed: 6, opened: time.Now()}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	// Above the cap, as nile2 ran it (3.5/s against 0.6/s).
	bundle, err := solanaruntime.New(db, solanaclient.NewRPC(server.URL, 20), solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-cap-test"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	const head = 130
	node.mu.Lock()
	for position := uint64(101); position <= head; position++ {
		chain.blocks[position] = slotBlock(byte(position), byte(position-1))
	}
	chain.slot = head
	node.mu.Unlock()

	live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
	var failures []string
	deadline := time.Now().Add(45 * time.Second)
	next := int64(0)
	for runs := 0; time.Now().Before(deadline); runs++ {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		if err := live(ctx); err != nil {
			failures = append(failures, err.Error())
		}
		cancel()
		var checkpoint models.ChainSyncCheckpoint
		if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).
			Error; err != nil {
			t.Fatal(err)
		}
		if next = checkpoint.NextPosition; next > head {
			break
		}
	}
	t.Logf("getBlock served %d, refused %d, sent inside an announced pause %d; next position %d",
		node.served.Load(), node.refused.Load(), node.insidePause.Load(), next)
	if next <= head || len(failures) > 0 || node.insidePause.Load() > 0 {
		t.Fatalf("the scanner reached %d of %d with %d failed cycles (%v) and %d calls inside a pause; want the head, "+
			"no failed cycle and none", next-1, head, len(failures), failures, node.insidePause.Load())
	}
}
