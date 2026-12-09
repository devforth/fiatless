package runtime_test

import (
	"cmp"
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

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/sethvargo/go-envconfig"
)

func paceSetting(name string, fallback float64) float64 {
	if value, err := strconv.ParseFloat(os.Getenv("FIATLESS_SOLANA_PACE_"+name), 64); err == nil {
		return value
	}
	return fallback
}

// A provider's limit counted in fixed windows opened by the first call after the last one ended; past it a 429 with
// Retry-After to the window's end, and a refused call counts too.
type window struct {
	length time.Duration
	limit  int
	opened time.Time
	used   int
}

func (w *window) spend(now time.Time, cost int) (refused bool, wait int) {
	if w.limit <= 0 {
		return false, 0
	}
	if now.Sub(w.opened) >= w.length {
		w.opened, w.used = now, 0
	}
	w.used += cost
	return w.used > w.limit, int(math.Ceil(w.opened.Add(w.length).Sub(now).Seconds()))
}

// Alchemy's compute units a call, read 2026-11-21 (PROV-50); the rest of the methods 10.
var computeUnits = map[string]int{"getBlock": 40, "getLatestBlockhash": 20, "getBlocks": 10}

// A node making rate slots a second, answering getBlock in blockMin..blockMax and other calls in otherMin..otherMax,
// under a per-method cap on getBlock and a compute budget every method spends.
type pacedNode struct {
	genesis            solanago.Hash
	start              time.Time
	base               uint64
	rate               float64
	blockMin, blockMax time.Duration
	otherMin, otherMax time.Duration
	// Every skipEvery-th slot holds no block (0: none); mainnet skips about one in 25.
	skipEvery uint64

	mu sync.Mutex
	// getBlock calls a second, as api.devnet.solana.com's tier counts them; and compute units every call spends.
	cap, budget window
	rng         *rand.Rand
	calls       map[string]int
	refused     atomic.Int64
}

func (n *pacedNode) head(now time.Time) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.base + uint64(now.Sub(n.start).Seconds()*n.rate)
}

func (n *pacedNode) skipped(slot uint64) bool { return n.skipEvery > 0 && slot%n.skipEvery == 0 }

// The newest produced slot at or below slot, and its height: one more per produced block.
func (n *pacedNode) produced(slot uint64) (uint64, uint64) {
	for n.skipped(slot) {
		slot--
	}
	if n.skipEvery == 0 {
		return slot, slot
	}
	return slot, slot - slot/n.skipEvery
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

// Within the cap and the budget, or the refusal either answers with; true when it refused.
func (n *pacedNode) limited(w http.ResponseWriter, id json.RawMessage, method string) bool {
	now := time.Now()
	n.mu.Lock()
	refused, wait := n.budget.spend(now, cmp.Or(computeUnits[method], 10))
	if method == "getBlock" {
		capped, capWait := n.cap.spend(now, 1)
		if capped && !refused {
			refused, wait = true, capWait
		}
	}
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
	if n.limited(w, asked.ID, asked.Method) {
		return
	}
	var result any
	var refusal map[string]any
	switch asked.Method {
	case "getGenesisHash":
		result = n.genesis.String()
	case "getLatestBlockhash":
		n.sleep(n.otherMin, n.otherMax)
		head, height := n.produced(n.head(time.Now()))
		result = map[string]any{"context": map[string]any{"slot": head},
			"value": map[string]any{"blockhash": n.hash(head).String(), "lastValidBlockHeight": height + 150}}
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
			if !n.skipped(slot) {
				blocks = append(blocks, slot)
			}
		}
		result = blocks
	case "getBlock":
		n.sleep(n.blockMin, n.blockMax)
		slot, _ := strconv.ParseUint(string(asked.Params[0]), 10, 64)
		if slot > n.head(time.Now()) {
			refusal = map[string]any{"code": -32004, "message": fmt.Sprintf("Block not available for slot %d", slot)}
			break
		}
		if n.skipped(slot) {
			refusal = map[string]any{"code": -32007, "message": fmt.Sprintf(
				"Slot %d was skipped, or missing due to ledger jump to recent snapshot", slot)}
			break
		}
		parent, _ := n.produced(slot - 1)
		_, height := n.produced(slot)
		block := map[string]any{
			"blockhash": n.hash(slot).String(), "previousBlockhash": n.hash(parent).String(),
			"parentSlot": parent, "blockTime": int64(1_700_000_000) + int64(slot)/4, "blockHeight": height,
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

// A devnet-paced node (4.2 slots/s, one in 25 skipped, getBlock 150-400 ms) under its limits; FIATLESS_SOLANA_PACE_
// {SLOTS,SKIP,BLOCK_MIN_MS,BLOCK_MAX_MS,OTHER_MIN_MS,OTHER_MAX_MS} change them.
func newPacedNode(t *testing.T, getBlockCap, computeBudget int) *pacedNode {
	t.Helper()
	ms := func(name string, fallback float64) time.Duration {
		return time.Duration(paceSetting(name, fallback)) * time.Millisecond
	}
	return &pacedNode{
		genesis: clusterGenesis(t, solanaruntime.DevnetReference), start: time.Now(), base: 523_000_000,
		rate: paceSetting("SLOTS", 4.2), skipEvery: uint64(paceSetting("SKIP", 25)),
		blockMin: ms("BLOCK_MIN_MS", 150), blockMax: ms("BLOCK_MAX_MS", 400),
		otherMin: ms("OTHER_MIN_MS", 40), otherMax: ms("OTHER_MAX_MS", 130),
		cap:    window{length: time.Second, limit: getBlockCap},
		budget: window{length: 10 * time.Second, limit: 10 * computeBudget},
		rng:    rand.New(rand.NewSource(30)), calls: map[string]int{},
	}
}

// SOLANA_RPS's default (app/chains/solana.go). At 6 under the cap of 6 it never caught up: 92 refusals in 415 s.
const shippedRPS = 5.8

// The confirmation count a new network is seeded with.
func shippedConfirmations(t *testing.T) int64 {
	t.Helper()
	var shipped solanaruntime.Config
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &shipped, Lookuper: envconfig.MapLookuper(map[string]string{}),
	}); err != nil {
		t.Fatal(err)
	}
	return shipped.RequiredConfirmations
}

// D-SOL-1 (SOL-25) measured: the live task as tasks.Schedule runs it (45 s runs, the next one at the next 1 s tick)
// against a devnet-paced node, at the shipped client rate and confirmation count. R30F-SOL-PACE: under a cap of 6
// getBlock a second the scanner read 3.6-3.8 of devnet's 4.2 slots a second and never caught up from 600 behind, a
// skipped slot costing four getBlock calls and every 429 pausing the head reads too. Started 600 behind, under that
// cap, under Alchemy's free 300 compute units a second and uncapped, the lag now falls at 1.5 slots a second or more
// to 20 or less within 400 s, then stays there with the spend gate admitting payouts (the lag under the count at its
// last head read, sampled four times a second as a claim meets it). FIATLESS_SOLANA_PACE_{BEHIND,HOLD,RPS,
// HISTORY_RPS} change the start, the time held at the tip, the rate and a second client's getBlock calls a second.
func TestTheLiveScannerCatchesUpAndKeepsPaceUnderAProvidersLimits(t *testing.T) {
	testutil.Budget(t)
	rps, confirmations := paceSetting("RPS", shippedRPS), shippedConfirmations(t)
	for _, limits := range []struct {
		name                  string
		getBlockCap, computes int
	}{
		{"a cap of 6 getBlock a second", 6, 0},
		{"300 compute units a second", 0, 300},
		{"no cap", 0, 0},
	} {
		t.Run(limits.name, func(t *testing.T) {
			t.Parallel()
			node := newPacedNode(t, limits.getBlockCap, limits.computes)
			result := runPace(t, node, rps, confirmations, paceSetting("BEHIND", 600),
				time.Duration(paceSetting("HOLD", 45))*time.Second)
			switch {
			case result.caughtUp == 0:
				t.Errorf("the lag fell from %d to %d in %s, never to 20: %s", result.startLag, result.endLag,
					result.ran.Round(time.Second), result.summary)
			case result.catchUp < 1.5:
				t.Errorf("the lag fell at %.2f slots a second, want 1.5 or more: %s", result.catchUp, result.summary)
			case result.caughtUp > 400*time.Second:
				t.Errorf("the lag reached 20 at %s, past 400 s: %s", result.caughtUp.Round(time.Second), result.summary)
			case result.worstHeld > 20:
				t.Errorf("caught up, the lag reached %d, past 20: %s", result.worstHeld, result.summary)
			case result.admitted < 0.9:
				t.Errorf("caught up, the spend gate admitted %.0f%% of samples, want 90%% or more: %s",
					100*result.admitted, result.summary)
			}
		})
	}
}

type paceResult struct {
	startLag, endLag int64
	// When the lag first reached 20, the slots a second it fell until then, and the worst lag and the share of
	// samples the gate admitted from 10 s later on.
	caughtUp  time.Duration
	catchUp   float64
	worstHeld int64
	admitted  float64
	ran       time.Duration
	summary   string
}

// Runs the live task, behind slots behind the node, until the lag reaches 20 or 400 s pass, then hold longer.
func runPace(
	t *testing.T, node *pacedNode, rps float64, confirmations int64, behind float64, hold time.Duration,
) paceResult {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	config := testConfig("solana-pace")
	config.RequiredConfirmations = confirmations
	bundle, err := solanaruntime.New(db, solanaclient.NewRPC(server.URL, rps),
		solanaruntime.Network{BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference}, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.mu.Lock()
	node.start = node.start.Add(-time.Duration(behind / node.rate * float64(time.Second)))
	node.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	if rate := paceSetting("HISTORY_RPS", 0); rate > 0 {
		history := solanaclient.NewRPC(server.URL, rate)
		go func() {
			for ctx.Err() == nil {
				slot, _ := node.produced(node.head(time.Now()) - 300)
				_, _ = history.GetBlockWithOpts(ctx, slot, &solanarpc.GetBlockOpts{
					TransactionDetails: solanarpc.TransactionDetailsNone})
			}
		}()
	}
	live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
	type sample struct {
		at       time.Duration
		lag      int64
		admitted bool
	}
	// The spend gate's own lag rule, on the checkpoint as the step left it.
	read := func(at time.Duration) sample {
		head := node.head(time.Now())
		var next int64
		s := sample{at: at}
		if err := db.Raw(`SELECT next_position, scanner_stale IS FALSE AND last_error IS NULL AND
			       COALESCE(scanner_lag_within_confirmations(blockchain_id, scanner_lag), false) AS admitted
			  FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`, blockchainID, chainsolana.Stream).
			Row().Scan(&next, &s.admitted); err != nil {
			// Read from the sampler's goroutine too, where Fatal may not run.
			t.Error(err)
		}
		s.lag = int64(head) - (next - 1)
		return s
	}
	began := time.Now()
	var mu sync.Mutex
	samples := []sample{read(0)}
	caughtUp := time.Duration(0)
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for tick := time.NewTicker(250 * time.Millisecond); ctx.Err() == nil; <-tick.C {
			s := read(time.Since(began))
			mu.Lock()
			if s.at.Truncate(10*time.Second) != samples[len(samples)-1].at.Truncate(10*time.Second) {
				t.Logf("t=%5.1fs lag=%d admitted=%t", s.at.Seconds(), s.lag, s.admitted)
			}
			if caughtUp == 0 && s.lag <= 20 {
				caughtUp = s.at
			}
			samples = append(samples, s)
			mu.Unlock()
		}
	}()
	failures := map[string]int{}
	for {
		mu.Lock()
		reached := caughtUp
		mu.Unlock()
		if elapsed := time.Since(began); elapsed > 400*time.Second || reached > 0 && elapsed > reached+hold {
			break
		}
		run := time.Now()
		runCtx, cancel := tasks.RunContext(context.Background(), 45*time.Second)
		if err := live(runCtx); err != nil {
			text := err.Error()
			failures[text[:min(len(text), 160)]]++
		}
		cancel()
		time.Sleep(time.Second - time.Since(run)%time.Second)
	}
	stop()
	<-sampled
	result := paceResult{startLag: samples[0].lag, endLag: samples[len(samples)-1].lag, caughtUp: caughtUp,
		ran: time.Since(began)}
	open, held := 0, 0
	for _, s := range samples {
		// Settled: the lag still falls past 20 a moment after first reaching it.
		if caughtUp > 0 && s.at >= caughtUp+10*time.Second {
			held++
			result.worstHeld = max(result.worstHeld, s.lag)
			if s.admitted {
				open++
			}
		}
	}
	if caughtUp > 0 {
		result.catchUp = float64(result.startLag-20) / caughtUp.Seconds()
		result.admitted = float64(open) / float64(max(held, 1))
	}
	node.mu.Lock()
	calls := fmt.Sprint(node.calls)
	node.mu.Unlock()
	reachedAt := "never"
	if caughtUp > 0 {
		reachedAt = fmt.Sprintf("at %.1fs (%.2f slots/s)", caughtUp.Seconds(), result.catchUp)
	}
	result.summary = fmt.Sprintf("lag %d at the start, 20 %s, then at most %d 10 s on, %d at the end; admitted in %d "+
		"of %d samples from 10 s on; refused %d; calls %s; failed runs %v", result.startLag, reachedAt,
		result.worstHeld, result.endLag, open, held, node.refused.Load(), calls, failures)
	t.Logf("RESULT %s", result.summary)
	return result
}
