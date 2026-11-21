package runtime_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	solanaclient "fiatless/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
)

func paceSetting(name string, fallback float64) float64 {
	if value, err := strconv.ParseFloat(os.Getenv("FIATLESS_SOLANA_PACE_"+name), 64); err == nil {
		return value
	}
	return fallback
}

// A node making rate slots a second, answering getBlock in blockMin..blockMax and other calls in otherMin..otherMax,
// and letting cap getBlock calls through a second (a 429 with Retry-After past it; a refused call counts too).
type pacedNode struct {
	genesis            solanago.Hash
	start              time.Time
	base               uint64
	rate               float64
	blockMin, blockMax time.Duration
	otherMin, otherMax time.Duration
	cap                int

	mu      sync.Mutex
	opened  time.Time
	used    int
	rng     *rand.Rand
	calls   map[string]int
	refused atomic.Int64
}

func (n *pacedNode) head(now time.Time) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.base + uint64(now.Sub(n.start).Seconds()*n.rate)
}

func (n *pacedNode) hash(slot uint64) solanago.Hash {
	var value solanago.Hash
	value[0] = 0x5a
	binary.BigEndian.PutUint64(value[24:], slot)
	return value
}

func (n *pacedNode) sleep(lo, hi time.Duration) {
	n.mu.Lock()
	pause := lo + time.Duration(n.rng.Int63n(int64(hi-lo)+1))
	n.mu.Unlock()
	time.Sleep(pause)
}

// Under the cap, or the refusal the cap answers with; true when it refused.
func (n *pacedNode) capped(w http.ResponseWriter, id json.RawMessage) bool {
	if n.cap <= 0 {
		return false
	}
	now := time.Now()
	n.mu.Lock()
	if now.Sub(n.opened) >= time.Second {
		n.opened, n.used = now, 0
	}
	n.used++
	refused, wait := n.used > n.cap, int(math.Ceil(n.opened.Add(time.Second).Sub(now).Seconds()))
	n.mu.Unlock()
	if !refused {
		return false
	}
	n.refused.Add(1)
	w.Header().Set("Retry-After", strconv.Itoa(wait))
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":429,"message":"Too many requests for a specific RPC call"}}`, id)
	return true
}

func (n *pacedNode) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	var asked struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&asked); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	n.calls[asked.Method]++
	n.mu.Unlock()
	var result any
	var refusal map[string]any
	switch asked.Method {
	case "getGenesisHash":
		result = n.genesis.String()
	case "getLatestBlockhash":
		n.sleep(n.otherMin, n.otherMax)
		head := n.head(time.Now())
		result = map[string]any{"context": map[string]any{"slot": head},
			"value": map[string]any{"blockhash": n.hash(head).String(), "lastValidBlockHeight": head + 150}}
	case "getBlocks":
		n.sleep(n.otherMin, n.otherMax)
		start, _ := strconv.ParseUint(string(asked.Params[0]), 10, 64)
		end := n.head(time.Now())
		if len(asked.Params) > 1 && asked.Params[1][0] != '{' {
			last, _ := strconv.ParseUint(string(asked.Params[1]), 10, 64)
			end = min(end, last)
		}
		blocks := []uint64{}
		for slot := start; slot <= end; slot++ {
			blocks = append(blocks, slot)
		}
		result = blocks
	case "getBlock":
		if n.capped(w, asked.ID) {
			return
		}
		n.sleep(n.blockMin, n.blockMax)
		slot, _ := strconv.ParseUint(string(asked.Params[0]), 10, 64)
		if slot > n.head(time.Now()) {
			refusal = map[string]any{"code": -32004, "message": fmt.Sprintf("Block not available for slot %d", slot)}
			break
		}
		block := map[string]any{
			"blockhash": n.hash(slot).String(), "previousBlockhash": n.hash(slot - 1).String(),
			"parentSlot": slot - 1, "blockTime": int64(1_700_000_000) + int64(slot)/4, "blockHeight": slot,
		}
		if strings.Contains(string(asked.Params[1]), `"accounts"`) {
			block["transactions"] = []any{}
		}
		result = block
	default:
		http.Error(w, "unexpected "+asked.Method, http.StatusBadRequest)
		return
	}
	answer := map[string]any{"jsonrpc": "2.0", "id": asked.ID, "result": result}
	if refusal != nil {
		answer = map[string]any{"jsonrpc": "2.0", "id": asked.ID, "error": refusal}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// D-SOL-1 (SOL-25) measured: the live task as tasks.Schedule runs it (45 s runs, the next one at the next 1 s tick)
// against a paced node, the scanner's rate after 20 s of warm-up against the chain's. FIATLESS_SOLANA_PACE=1 runs it;
// the defaults are devnet's (4.2 slots/s, getBlock 150-400 ms, 6 getBlock a second, SOLANA_RPS 10), and
// FIATLESS_SOLANA_PACE_{SLOTS,BLOCK_MIN_MS,BLOCK_MAX_MS,OTHER_MIN_MS,OTHER_MAX_MS,CAP,RPS,BEHIND,SECONDS} change them.
func TestTheLiveScannerKeepsPaceWithAPacedNode(t *testing.T) {
	if os.Getenv("FIATLESS_SOLANA_PACE") != "1" {
		t.Skip("a wall-clock measurement of minutes; FIATLESS_SOLANA_PACE=1 runs it")
	}
	ms := func(name string, fallback float64) time.Duration {
		return time.Duration(paceSetting(name, fallback)) * time.Millisecond
	}
	duration := time.Duration(paceSetting("SECONDS", 150)) * time.Second
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &pacedNode{
		genesis: clusterGenesis(t, solanaruntime.DevnetReference), start: time.Now(), base: 523_000_000,
		rate:     paceSetting("SLOTS", 4.2),
		blockMin: ms("BLOCK_MIN_MS", 150), blockMax: ms("BLOCK_MAX_MS", 400),
		otherMin: ms("OTHER_MIN_MS", 40), otherMax: ms("OTHER_MAX_MS", 130),
		cap: int(paceSetting("CAP", 6)), rng: rand.New(rand.NewSource(30)), calls: map[string]int{},
		opened: time.Now(),
	}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	bundle, err := solanaruntime.New(db, solanaclient.NewRPC(server.URL, paceSetting("RPS", 10)),
		solanaruntime.Network{BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference},
		testConfig("solana-pace"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if behind := paceSetting("BEHIND", 0); behind > 0 {
		node.mu.Lock()
		node.start = node.start.Add(-time.Duration(behind / node.rate * float64(time.Second)))
		node.mu.Unlock()
	}
	live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
	next := func() int64 {
		var checkpoint models.ChainSyncCheckpoint
		if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).
			Error; err != nil {
			t.Fatal(err)
		}
		return checkpoint.NextPosition
	}
	type sample struct {
		at   time.Duration
		next int64
		head uint64
	}
	began := time.Now()
	samples := []sample{{0, next(), node.head(time.Now())}}
	failures := map[string]int{}
	for time.Since(began) < duration {
		run := time.Now()
		ctx, cancel := tasks.RunContext(context.Background(), 45*time.Second)
		if err := live(ctx); err != nil {
			text := err.Error()
			failures[text[:min(len(text), 160)]]++
		}
		cancel()
		if last := samples[len(samples)-1]; time.Since(began)-last.at >= 10*time.Second {
			s := sample{time.Since(began), next(), node.head(time.Now())}
			samples = append(samples, s)
			t.Logf("t=%5.1fs next=%d head=%d lag=%d", s.at.Seconds(), s.next, s.head, int64(s.head)-(s.next-1))
		}
		time.Sleep(time.Second - time.Since(run)%time.Second)
	}
	end := sample{time.Since(began), next(), node.head(time.Now())}
	warm := samples[0]
	for _, s := range samples {
		if s.at >= 20*time.Second {
			warm = s
			break
		}
	}
	scanner := float64(end.next-warm.next) / (end.at - warm.at).Seconds()
	chain := float64(end.head-warm.head) / (end.at - warm.at).Seconds()
	node.mu.Lock()
	calls := fmt.Sprint(node.calls)
	node.mu.Unlock()
	t.Logf("RESULT scanner %.2f slots/s against the chain's %.2f; lag %d at start, %d at the end; getBlock refused %d; "+
		"calls %s; failed runs %v", scanner, chain, int64(samples[0].head)-(samples[0].next-1),
		int64(end.head)-(end.next-1), node.refused.Load(), calls, failures)
	if lag := int64(end.head) - (end.next - 1); scanner < chain*0.98 && lag > 20 {
		t.Errorf("the scanner reads %.2f slots/s, below the chain's %.2f, and ends %d slots behind", scanner, chain, lag)
	}
}
