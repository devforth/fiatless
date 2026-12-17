package readers

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A clock scale times real: the pacer's day passes in minutes while the runs keep their own real deadlines.
type scaledClock struct {
	start, base time.Time
	scale       float64
}

func (c *scaledClock) now() time.Time {
	return c.base.Add(time.Duration(float64(time.Since(c.start)) * c.scale))
}

func (c *scaledClock) real(d time.Duration) time.Duration { return time.Duration(float64(d) / c.scale) }

func (c *scaledClock) sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(c.real(d))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A free plan's node: each call waits on the account's pacer, as the gRPC interceptor makes it, then a 150 ms round trip.
// reads counts the balance reads paid for.
type freePlanTron struct {
	clock *scaledClock
	pacer *credits.Pacer
	reads atomic.Int64
}

func (n *freePlanTron) call(ctx context.Context, method string) error {
	if err := n.pacer.Wait(ctx, method); err != nil {
		return err
	}
	if method != credits.SolidifiedHeadMethod {
		n.reads.Add(1)
	}
	return n.clock.sleep(ctx, 150*time.Millisecond)
}

func (n *freePlanTron) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	return scan.Head{Position: 10}, n.call(ctx, credits.SolidifiedHeadMethod)
}

func (n *freePlanTron) SolidifiedBalance(ctx context.Context, _ string) (*big.Int, error) {
	return new(big.Int), n.call(ctx, balanceMethod)
}

func (n *freePlanTron) TRC20Balance(ctx context.Context, _, _ string) (*big.Int, error) {
	return new(big.Int), n.call(ctx, "/protocol.WalletSolidity/TriggerConstantContract")
}

const balanceMethod = "/protocol.WalletSolidity/GetAccount"

// count addresses that accept TRX and tokens listed tokens, as the merchant API's default makes them, never read,
// history walked, and a scanner through 10.
func seedDueWallets(t *testing.T, count, tokens int) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network, coinID, chainID, metaID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'CN')`, coinID,
		"cn-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Chain', 'CN', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Pace test', 'CN', 'testnet')`,
		network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "pace test", VerificationSource: "test",
	}}, "pace-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	for token := range tokens {
		coin, contract := uuid.New(), fmt.Sprintf("0x%040x", 0xaa00+token)
		testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tok', 'TK')`, coin,
			fmt.Sprintf("tk%d-%s", token, suffix))
		testutil.MustExec(t, db, `
			INSERT INTO chain_assets (
				id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id,
				state, deposit_enabled, verified_position
			) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?,
			          'active', true, 0)`, uuid.New(), network, "evm_erc20:"+contract, contract, coin)
	}
	testutil.SeedCustodyRoot(t, db, metaID, network, "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA")
	testutil.MustExec(t, db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), '0x' || lpad(to_hex(n), 40, '0'), ?, n, 'm/44h/60h/0h/0/' || n, now(), now()
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			history_sync_status, history_sync_completed_at, accepts_all_assets
		) SELECT id, ?, id, 'due-' || address, 'default', address, 'active', 'pace test', 'completed', now(), true
		    FROM made`,
		metaID, count, network)
	for position := int64(1); position <= 10; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
			uuid.New(), network, position, blockHash(position), blockHash(position-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag
		) SELECT ?, ?, 'live:eip155:canonical:v1', 11, id, block_hash, 1, 1, 10, block_hash, 10, block_hash,
		         now(), now(), false, 0
		    FROM chain_blocks WHERE blockchain_id = ? AND position = 10`, uuid.New(), network, network)
	return db, network
}

// A free plan's pacer on clock in cheap mode, the scanner's share holding dayTokens; spent, the balance checks' share
// is spent too, by reads until one waits for it.
func freePlanPacer(t *testing.T, clock *scaledClock, dayTokens float64, spent bool) *credits.Pacer {
	t.Helper()
	pacer := credits.NewPacerOn(clock.now, clock.sleep, dayTokens)
	pacer.SetPlan(true, credits.DefaultPerSecond)
	for waited := time.Duration(0); spent && waited < 5*time.Second; {
		before := clock.now()
		if err := pacer.Wait(credits.BalanceCheck(context.Background()), balanceMethod); err != nil {
			t.Fatal(err)
		}
		waited = clock.now().Sub(before)
	}
	return pacer
}

// The balance checks' task as production schedules it, on clock: tasks.Schedule's gocron job starts a run every
// CycleDelay from the last one's start, each under its Timeout, its calls marked as chains.balanceChecks marks them.
// It runs until done, or until bound runs have finished, and fails unless the runs started a minute apart: the
// cadence the budgets below are measured on is the scheduler's own, not a model of it. It returns the runs started and
// how many failed.
func runScheduled(
	t *testing.T, clock *scaledClock, db *gorm.DB, network uuid.UUID, read depositrecon.Reader, bound int,
	done func() bool,
) (runs int, failed int64) {
	t.Helper()
	task := depositrecon.Task(db, network, read)
	cycle, wantCycle := clock.real(*task.CycleDelay), time.Minute
	task.Timeout, task.CycleDelay = clock.real(task.Timeout), &cycle
	var mu sync.Mutex
	var starts []time.Time
	do := task.Do
	task.Do = func(ctx context.Context) error {
		mu.Lock()
		starts = append(starts, clock.now())
		mu.Unlock()
		return do(credits.BalanceCheck(ctx))
	}
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Schedule(scheduler, db, task); err != nil {
		t.Fatal(err)
	}
	scheduler.Start()
	for {
		time.Sleep(cycle / 4)
		mu.Lock()
		runs = len(starts)
		mu.Unlock()
		// One run at a time: the one past the bound starts once the bound's own has finished.
		if runs > bound || done() {
			break
		}
	}
	if err := scheduler.Shutdown(); err != nil {
		t.Fatalf("stop the scheduler: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var gaps []time.Duration
	for index := 1; index < len(starts); index++ {
		gaps = append(gaps, starts[index].Sub(starts[index-1]))
	}
	slices.Sort(gaps)
	if len(gaps) < 2 {
		t.Fatalf("%d runs started, too few to measure their cadence", len(starts))
	}
	if median := gaps[len(gaps)/2]; (median - wantCycle).Abs() > wantCycle/10 {
		t.Fatalf("%d runs started a median %v apart, want production's %v from start to start", len(starts), median,
			wantCycle)
	}
	if err := db.Raw(`SELECT failure_count FROM task_health WHERE task_name = ?`, task.Name).Row().
		Scan(&failed); err != nil {
		t.Fatalf("read the runs' health: %v", err)
	}
	return len(starts), failed
}

// The Tron reconciliation on a free plan, as its task runs it, on the balance checks' share of the account's pacer,
// beside a scanner paying cheap mode's idle spend (a 495-credit range every 30 s) on the same pacer, at 15 times real.
// Many wallets due at once, as a bulk creation or dust to each leaves them: every run keeps what it read and is clean,
// and the scanner keeps its pace.
func TestTronBalanceChecksAdvanceEveryRunBesideTheScannerOnAFreePlan(t *testing.T) {
	testutil.Budget(t)
	const runs, scale = 10, 15
	for _, shape := range []struct {
		name    string
		wallets int
		fresh   bool
	}{
		{"1,000 wallets due, both shares spent", 1000, false},
		{"1,000 wallets due, a fresh start", 1000, true},
		{"150 wallets due, both shares spent", 150, false},
		{"100 wallets due, a fresh start", 100, true},
	} {
		t.Run(shape.name, func(t *testing.T) {
			db, network := seedDueWallets(t, shape.wallets, 1)
			clock := &scaledClock{start: time.Now(), base: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), scale: scale}
			dayTokens := 0.0
			if shape.fresh {
				dayTokens = 100_000
			}
			node := &freePlanTron{clock: clock, pacer: freePlanPacer(t, clock, dayTokens, !shape.fresh)}

			stop := make(chan struct{})
			var scanner sync.WaitGroup
			var mu sync.Mutex
			began, ranges := clock.now(), 0
			scanner.Go(func() {
				methods := []string{credits.BlockRangeMethod, credits.LogsMethod, credits.BlockNumberMethod,
					credits.HeadMethod}
				for next := clock.now(); ; next = next.Add(30 * time.Second) {
					select {
					case <-stop:
						return
					default:
					}
					if wait := next.Sub(clock.now()); wait > 0 {
						_ = clock.sleep(context.Background(), wait)
					}
					for _, method := range methods {
						if err := node.pacer.Wait(context.Background(), method); err != nil {
							t.Errorf("the scanner's %s: %v", method, err)
							return
						}
					}
					mu.Lock()
					ranges++
					mu.Unlock()
				}
			})
			defer func() { close(stop); scanner.Wait() }()

			type cycle struct{ asked, read int }
			var cycles []cycle
			inner := Tron(node)
			read := func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
				readings, err := inner(ctx, wallets)
				mu.Lock()
				cycles = append(cycles, cycle{len(wallets), len(readings)})
				mu.Unlock()
				return readings, err
			}
			if _, failed := runScheduled(t, clock, db, network, read, runs, func() bool { return false }); failed != 0 {
				t.Errorf("%d runs failed, want every run clean", failed)
			}
			mu.Lock()
			defer mu.Unlock()
			// The run past the bound is cut by the scheduler's stop.
			for index, run := range cycles[:min(runs, len(cycles))] {
				t.Logf("run %d: %d wallets due to it, %d readings", index+1, run.asked, run.read)
				if run.asked > 0 && run.read == 0 {
					t.Errorf("run %d of %d due wallets read nothing; want each run keeping what it read", index+1,
						run.asked)
				}
			}
			behind := int(clock.now().Sub(began)/(30*time.Second)) + 1 - ranges
			t.Logf("the scanner read %d ranges in %s, %d behind its schedule", ranges, clock.now().Sub(began).Round(time.Second),
				behind)
			if behind > 2 {
				t.Fatalf("the scanner fell %d ranges behind beside the balance checks: they took its share", behind)
			}
		})
	}
}

// Addresses wider than a run, on a free plan, as production schedules the checks: a run a minute from start to start,
// the checks' hour of burst spent, and a scanner spending its whole share (a catch-up, or a volume near the plan's),
// so the checks' share refills at 500,000 credits a day and pays a run about 2.3 balance reads past its two head
// reads. 100 addresses accept TRX and every listed token, wider than a run: each run resumes inside the address it
// stopped in, and every asset of every address is read and paired within a quarter more runs than those reads need at
// that pay. The scanner holds none of their windows, so no pair is compared. The database's time does not scale with
// the clock: a run's last quarter is 125 ms of real time, so one run in a hundred may fail on it.
func TestTronBalanceChecksReadAddressesWiderThanARunOnAFreePlan(t *testing.T) {
	testutil.Budget(t)
	const addresses, scale = 100, 120
	headReads := 2 * float64(credits.Cost(credits.SolidifiedHeadMethod))
	paid := (float64(credits.BalanceCheckCredits)/86_400*time.Minute.Seconds() - headReads) /
		float64(credits.Cost(balanceMethod))
	for _, tokens := range []int{3, 7} {
		t.Run(fmt.Sprintf("TRX and %d tokens", tokens), func(t *testing.T) {
			db, network := seedDueWallets(t, addresses, tokens)
			clock := &scaledClock{start: time.Now(), base: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), scale: scale}
			node := &freePlanTron{clock: clock, pacer: freePlanPacer(t, clock, 0, true)}
			// Always another range to read: the scanner spends its share as it refills, so none spills to the checks.
			stop := make(chan struct{})
			var scanner sync.WaitGroup
			scanner.Go(func() {
				methods := []string{credits.BlockRangeMethod, credits.LogsMethod, credits.BlockNumberMethod,
					credits.HeadMethod}
				for call := 0; ; call++ {
					select {
					case <-stop:
						return
					default:
					}
					if err := node.pacer.Wait(context.Background(), methods[call%len(methods)]); err != nil {
						t.Errorf("the scanner's %s: %v", methods[call%len(methods)], err)
						return
					}
				}
			})
			defer func() { close(stop); scanner.Wait() }()

			pairs := addresses * (1 + tokens)
			bound := int(math.Ceil(float64(2*pairs) / paid * 1.25))
			paired := func() (count int) {
				if err := db.Raw(`SELECT count(*) FROM deposit_balance_readings
					WHERE blockchain_id = ? AND earlier_balance IS NOT NULL`, network).Row().Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			began := clock.now()
			runs, failed := runScheduled(t, clock, db, network, Tron(node), bound, func() bool { return paired() == pairs })
			var complete int
			if err := db.Raw(`
				SELECT count(*) FROM (
				    SELECT deposit_wallet_id FROM deposit_balance_readings
				     WHERE blockchain_id = ? AND earlier_balance IS NOT NULL
				     GROUP BY deposit_wallet_id HAVING count(*) = ?) AS complete`, network, 1+tokens).
				Row().Scan(&complete); err != nil {
				t.Fatal(err)
			}
			t.Logf("%d addresses of TRX and %d tokens: %d runs over %s, %d failed, %d balance reads (%.2f a run, the "+
				"share pays %.2f), %d of %d addresses read and paired in full; bound %d runs", addresses, tokens, runs,
				clock.now().Sub(began).Round(time.Minute), failed, node.reads.Load(),
				float64(node.reads.Load())/float64(runs), paid, complete, addresses, bound)
			if failed*100 > int64(runs) {
				t.Errorf("%d of %d runs failed, want at most one in a hundred", failed, runs)
			}
			if complete != addresses {
				t.Fatalf("%d of %d addresses read and paired in full after %d runs, want all within %d", complete,
					addresses, runs, bound)
			}
		})
	}
}
