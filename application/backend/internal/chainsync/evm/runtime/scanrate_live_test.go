package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	eth_client "github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Measures the composed live task against a real node; CI never sets FIATLESS_SCANRATE_URL.
func TestLiveScanRateAgainstARealNode(t *testing.T) {
	cfg := loadScanRateConfig(t)
	ctx := context.Background()

	free, err := eth_client.NewRestrictedEthereumClient(cfg.URL, 0, false)
	if err != nil {
		t.Fatalf("unlimited client: %v", err)
	}
	defer free.Close()

	report := scanRateReport{Config: cfg, StartedAt: time.Now().UTC()}
	report.Probe = probeBlockReads(t, ctx, cfg, free)

	for report.Blocks < cfg.Blocks && len(report.Bursts) < cfg.MaxBursts {
		burst := runScanBurst(t, ctx, cfg, free)
		report.Bursts = append(report.Bursts, burst)
		report.Blocks += burst.Blocks
		report.Seconds += burst.Seconds
		t.Logf("burst %d: %d blocks in %.1fs (%.2f blocks/s), lag %d -> %d, stop %s, idle %.1fs, failed runs %d",
			len(report.Bursts), burst.Blocks, burst.Seconds, burst.BlocksPerSecond,
			burst.StartLag, burst.EndLag, burst.Stop, burst.IdleSeconds, burst.FailedRuns)
	}
	if report.Seconds > 0 {
		report.BlocksPerSecond = float64(report.Blocks) / report.Seconds
	}
	t.Logf("TOTAL %s: %d blocks in %.1fs = %.2f blocks/s at %.0f RPS",
		cfg.Label, report.Blocks, report.Seconds, report.BlocksPerSecond, cfg.RPS)

	if cfg.Out != "" {
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Out, encoded, 0o644); err != nil {
			t.Fatalf("write report: %v", err)
		}
	}
	if report.Blocks < cfg.Blocks {
		t.Errorf("measured %d blocks, want at least %d", report.Blocks, cfg.Blocks)
	}
}

type scanRateConfig struct {
	Label     string
	URL       string `json:"-"`
	ChainID   int64
	RPS       float64
	Prefetch  int
	Blocks    int64
	StartLag  int64
	Wall      int64
	MaxBurst  time.Duration
	MaxBursts int
	Out       string `json:"-"`
}

func loadScanRateConfig(t *testing.T) scanRateConfig {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("FIATLESS_SCANRATE_URL"))
	if url == "" {
		t.Skip("set FIATLESS_SCANRATE_URL to measure the live scanner against a real node")
	}
	number := func(name string, fallback float64) float64 {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			return fallback
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return value
	}
	return scanRateConfig{
		Label:     os.Getenv("FIATLESS_SCANRATE_LABEL"),
		URL:       url,
		ChainID:   int64(number("FIATLESS_SCANRATE_CHAIN_ID", 97)),
		RPS:       number("FIATLESS_SCANRATE_RPS", 10),
		Prefetch:  int(number("FIATLESS_SCANRATE_PREFETCH", 0)),
		Blocks:    int64(number("FIATLESS_SCANRATE_BLOCKS", 300)),
		StartLag:  int64(number("FIATLESS_SCANRATE_START_LAG", 100)),
		Wall:      int64(number("FIATLESS_SCANRATE_WALL", 110)),
		MaxBurst:  time.Duration(number("FIATLESS_SCANRATE_MAX_BURST_SECONDS", 240)) * time.Second,
		MaxBursts: int(number("FIATLESS_SCANRATE_MAX_BURSTS", 8)),
		Out:       os.Getenv("FIATLESS_SCANRATE_OUT"),
	}
}

type scanRateReport struct {
	Config          scanRateConfig
	StartedAt       time.Time
	Probe           blockReadProbe
	Bursts          []scanBurst
	Blocks          int64
	Seconds         float64
	BlocksPerSecond float64
}

// One sequential block read after another, with no limiter: what the node itself costs.
type blockReadProbe struct {
	Blocks             int
	Transactions       int
	BlockReadMedianMS  float64
	BlockReadP90MS     float64
	DecodePerBlockMS   float64
	Calls              map[string]callSummary
	TraceMode          string
	MissingStateErrors int
}

type scanBurst struct {
	Blocks          int64
	Seconds         float64
	BlocksPerSecond float64
	StartLag        int64
	EndLag          int64
	Stop            string
	Runs            int
	FailedRuns      int
	Failures        []string
	IdleSeconds     float64
	DBSeconds       float64
	DBStatements    int
	Calls           map[string]callSummary
	RequestsPerBlk  float64
}

type callSummary struct {
	Count  int
	Errors int
	MeanMS float64
	P50MS  float64
	P90MS  float64
	MaxMS  float64
}

func probeBlockReads(t *testing.T, ctx context.Context, cfg scanRateConfig, free *eth_client.EthereumClient) blockReadProbe {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	seedRuntimeNetwork(t, db, blockchainID, cfg.ChainID)
	snapshot, err := runtimeassets.Load(ctx, db, blockchainID)
	if err != nil {
		t.Fatalf("load decoder snapshot: %v", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatal(err)
	}
	node := newTimedNode(free)
	source, err := chainevm.NewRPCSource(node, chainevm.RPCSourceConfig{ChainID: big.NewInt(cfg.ChainID)})
	if err != nil {
		t.Fatal(err)
	}
	head, err := free.BlockNumber(ctx)
	if err != nil {
		t.Fatalf("read head: %v", err)
	}
	var probe blockReadProbe
	var reads []time.Duration
	var decode time.Duration
	for position := head - 45; position < head-15; position++ {
		started := time.Now()
		envelope, err := source.Block(ctx, position)
		reads = append(reads, time.Since(started))
		if err != nil {
			if strings.Contains(err.Error(), "missing trie node") {
				probe.MissingStateErrors++
			}
			t.Logf("probe block %d: %v", position, err)
			continue
		}
		probe.Blocks++
		probe.Transactions += len(envelope.Observations)
		started = time.Now()
		for _, observation := range envelope.Observations {
			if _, err := decoder.Decode(observation); err != nil {
				t.Fatalf("decode block %d: %v", position, err)
			}
		}
		decode += time.Since(started)
	}
	probe.BlockReadMedianMS, probe.BlockReadP90MS = percentileMS(reads, 0.5), percentileMS(reads, 0.9)
	if probe.Blocks > 0 {
		probe.DecodePerBlockMS = float64(decode.Microseconds()) / 1000 / float64(probe.Blocks)
	}
	probe.Calls = node.summary()
	probe.TraceMode = fmt.Sprint(node.traceMethods())
	return probe
}

func runScanBurst(t *testing.T, ctx context.Context, cfg scanRateConfig, free *eth_client.EthereumClient) scanBurst {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, cfg.ChainID)
	client, err := eth_client.NewRestrictedEthereumClient(cfg.URL, cfg.RPS, false)
	if err != nil {
		t.Fatalf("limited client: %v", err)
	}
	defer client.Close()
	node := newTimedNode(client)
	network := fixture.network
	network.Node = node
	// Zero keeps the schedule's depth.
	network.PrefetchDepth = cfg.Prefetch
	statements := &statementTimer{}
	config := testRuntimeConfig()
	config.MaxReorgDepth = 64
	bundle, err := evmruntime.NewBundle(ctx, db.Session(&gorm.Session{Logger: statements}),
		[]evmruntime.Network{network}, config)
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision: %v", err)
	}
	var live tasks.Task
	for _, task := range bundle.Tasks() {
		if strings.HasPrefix(task.Name, "canonical-evm-live-") {
			live = task
		}
	}
	if live.Do == nil {
		t.Fatal("no live task composed")
	}

	lagNow := func() (int64, int64, string) {
		var checkpoint struct {
			NextPosition int64
			LastError    *string
		}
		if err := db.Raw(`SELECT next_position, last_error FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
			blockchainID).Scan(&checkpoint).Error; err != nil {
			t.Fatalf("read checkpoint: %v", err)
		}
		head, err := free.BlockNumber(ctx)
		if err != nil {
			t.Fatalf("read head: %v", err)
		}
		lastError := ""
		if checkpoint.LastError != nil {
			lastError = *checkpoint.LastError
		}
		return int64(head) - (checkpoint.NextPosition - 1), checkpoint.NextPosition - 1, lastError
	}
	for {
		lag, _, _ := lagNow()
		if lag >= cfg.StartLag {
			break
		}
		time.Sleep(time.Second)
	}

	runs := &runLog{}
	live.Do = runs.wrap(live.Do)
	node.reset()
	statements.reset()
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Schedule(scheduler, nil, live); err != nil {
		t.Fatal(err)
	}
	startLag, startH, _ := lagNow()
	started := time.Now()
	scheduler.Start()

	burst := scanBurst{StartLag: startLag}
	var stoppedAt time.Time
	var stopH int64
	for {
		time.Sleep(500 * time.Millisecond)
		lag, h, _ := lagNow()
		elapsed := time.Since(started)
		switch {
		case lag <= 2 && elapsed > 3*time.Second:
			burst.Stop = "caught_up"
		case lag >= cfg.Wall && startLag < cfg.Wall:
			burst.Stop = "state_window"
		case elapsed >= cfg.MaxBurst:
			burst.Stop = "max_duration"
		default:
			continue
		}
		burst.EndLag, stopH, stoppedAt = lag, h, time.Now()
		break
	}
	dbSeconds, dbStatements := statements.snapshot()
	calls := node.summary()
	if err := scheduler.Shutdown(); err != nil {
		t.Logf("scheduler shutdown: %v", err)
	}

	burst.Blocks = stopH - startH
	burst.Seconds = stoppedAt.Sub(started).Seconds()
	if burst.Seconds > 0 {
		burst.BlocksPerSecond = float64(burst.Blocks) / burst.Seconds
	}
	burst.Runs, burst.FailedRuns, burst.Failures, burst.IdleSeconds = runs.account(started, stoppedAt)
	burst.DBSeconds, burst.DBStatements = dbSeconds, dbStatements
	burst.Calls = calls
	requests := 0
	for _, call := range calls {
		requests += call.Count
	}
	if burst.Blocks > 0 {
		burst.RequestsPerBlk = float64(requests) / float64(burst.Blocks)
	}
	return burst
}

type runRecord struct {
	start, end time.Time
	err        error
}

type runLog struct {
	mu   sync.Mutex
	runs []runRecord
}

func (l *runLog) wrap(do tasks.TaskFunc) tasks.TaskFunc {
	return func(ctx context.Context) error {
		started := time.Now()
		err := do(ctx)
		l.mu.Lock()
		l.runs = append(l.runs, runRecord{start: started, end: time.Now(), err: err})
		l.mu.Unlock()
		return err
	}
}

// Idle is the burst's time with no run in progress: the poll delay a lane waits between drains.
func (l *runLog) account(from, to time.Time) (runs, failed int, failures []string, idle float64) {
	l.mu.Lock()
	records := append([]runRecord(nil), l.runs...)
	l.mu.Unlock()
	sort.Slice(records, func(i, j int) bool { return records[i].start.Before(records[j].start) })
	cursor := from
	seen := map[string]bool{}
	for _, record := range records {
		if record.start.After(to) {
			break
		}
		runs++
		// A run still going at the stop is cut by the scheduler's shutdown, not by the node.
		if record.err != nil && !record.end.After(to) {
			failed++
			message := record.err.Error()
			if len(message) > 160 {
				message = message[:160]
			}
			if !seen[message] {
				seen[message] = true
				failures = append(failures, message)
			}
		}
		if record.start.After(cursor) {
			idle += record.start.Sub(cursor).Seconds()
		}
		if record.end.After(cursor) {
			cursor = record.end
		}
	}
	if to.After(cursor) {
		idle += to.Sub(cursor).Seconds()
	}
	return runs, failed, failures, idle
}

// Every node call the runtime makes, timed from the caller's side: limiter wait plus the round trip.
type timedNode struct {
	inner *eth_client.EthereumClient
	mu    sync.Mutex
	calls map[string][]timedCall
}

type timedCall struct {
	took time.Duration
	err  bool
}

func newTimedNode(inner *eth_client.EthereumClient) *timedNode {
	return &timedNode{inner: inner, calls: map[string][]timedCall{}}
}

func (n *timedNode) record(ctx context.Context, method string, started time.Time, err error) {
	if httpclient.IsBackground(ctx) {
		method += " (prefetch)"
	}
	n.mu.Lock()
	n.calls[method] = append(n.calls[method], timedCall{took: time.Since(started), err: err != nil})
	n.mu.Unlock()
}

func (n *timedNode) reset() {
	n.mu.Lock()
	n.calls = map[string][]timedCall{}
	n.mu.Unlock()
}

func (n *timedNode) traceMethods() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var methods []string
	for method, calls := range n.calls {
		if strings.Contains(method, "trace") {
			ok := 0
			for _, call := range calls {
				if !call.err {
					ok++
				}
			}
			methods = append(methods, fmt.Sprintf("%s ok=%d/%d", method, ok, len(calls)))
		}
	}
	sort.Strings(methods)
	return methods
}

func (n *timedNode) summary() map[string]callSummary {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]callSummary, len(n.calls))
	for method, calls := range n.calls {
		durations := make([]time.Duration, 0, len(calls))
		summary := callSummary{Count: len(calls)}
		var total time.Duration
		for _, call := range calls {
			durations = append(durations, call.took)
			total += call.took
			if call.err {
				summary.Errors++
			}
		}
		summary.MeanMS = float64(total.Microseconds()) / 1000 / float64(len(calls))
		summary.P50MS, summary.P90MS = percentileMS(durations, 0.5), percentileMS(durations, 0.9)
		summary.MaxMS = percentileMS(durations, 1)
		out[method] = summary
	}
	return out
}

func percentileMS(values []time.Duration, quantile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(quantile * float64(len(sorted)-1))
	return float64(sorted[index].Microseconds()) / 1000
}

func (n *timedNode) ChainID(ctx context.Context) (*big.Int, error) {
	started := time.Now()
	id, err := n.inner.ChainID(ctx)
	n.record(ctx, "eth_chainId", started, err)
	return id, err
}

func (n *timedNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	started := time.Now()
	header, err := n.inner.HeaderByNumber(ctx, number)
	n.record(ctx, "eth_getBlockByNumber(header)", started, err)
	return header, err
}

func (n *timedNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	started := time.Now()
	block, err := n.inner.BlockByNumber(ctx, number)
	n.record(ctx, "eth_getBlockByNumber(typed)", started, err)
	return block, err
}

func (n *timedNode) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	started := time.Now()
	receipt, err := n.inner.TransactionReceipt(ctx, hash)
	n.record(ctx, "eth_getTransactionReceipt", started, err)
	return receipt, err
}

func (n *timedNode) TransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	started := time.Now()
	transaction, pending, err := n.inner.TransactionByHash(ctx, hash)
	n.record(ctx, "eth_getTransactionByHash", started, err)
	return transaction, pending, err
}

func (n *timedNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	started := time.Now()
	err := n.inner.CallContext(ctx, result, method, args...)
	n.record(ctx, method, started, err)
	return err
}

func (n *timedNode) BatchCallContext(ctx context.Context, batch []gethrpc.BatchElem) error {
	started := time.Now()
	err := n.inner.BatchCallContext(ctx, batch)
	names := make([]string, 0, len(batch))
	for _, element := range batch {
		name := element.Method
		if len(element.Args) > 0 {
			name += "(" + fmt.Sprint(element.Args[0]) + ")"
		}
		names = append(names, name)
	}
	n.record(ctx, "batch["+strings.Join(names, ",")+"]", started, err)
	return err
}

// Times every statement the scanner sends; the commit itself is not traced.
type statementTimer struct {
	mu    sync.Mutex
	total time.Duration
	count int
}

func (s *statementTimer) LogMode(logger.LogLevel) logger.Interface      { return s }
func (s *statementTimer) Info(context.Context, string, ...interface{})  {}
func (s *statementTimer) Warn(context.Context, string, ...interface{})  {}
func (s *statementTimer) Error(context.Context, string, ...interface{}) {}

func (s *statementTimer) Trace(_ context.Context, begin time.Time, _ func() (string, int64), _ error) {
	elapsed := time.Since(begin)
	s.mu.Lock()
	s.total += elapsed
	s.count++
	s.mu.Unlock()
}

func (s *statementTimer) reset() {
	s.mu.Lock()
	s.total, s.count = 0, 0
	s.mu.Unlock()
}

func (s *statementTimer) snapshot() (float64, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total.Seconds(), s.count
}
