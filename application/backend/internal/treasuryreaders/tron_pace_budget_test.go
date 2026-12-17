package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/go-co-op/gocron/v2"
)

// scale times real: the pacer's day passes in minutes while the runs keep their own real deadlines.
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

// A free plan's node at a head of 100: each call waits on the account's pacer, as the gRPC interceptor makes it, then a
// 150 ms round trip. TRX names no block, as the plan refuses getaccountbalance.
type freePlanTronNode struct {
	clock *scaledClock
	pacer *credits.Pacer
}

func (n *freePlanTronNode) call(ctx context.Context, method string) error {
	if err := n.pacer.Wait(ctx, method); err != nil {
		return err
	}
	return n.clock.sleep(ctx, 150*time.Millisecond)
}

func (n *freePlanTronNode) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	return scan.Head{Position: 100, Hash: tronFamily.hash(100)}, n.call(ctx, credits.SolidifiedHeadMethod)
}

func (n *freePlanTronNode) Account(ctx context.Context, _ string, _ scan.Head) (TronAccount, error) {
	return TronAccount{Spendable: big.NewInt(5_000_000), Staked: new(big.Int), Unbound: errors.New("no history")},
		n.call(ctx, "/protocol.WalletSolidity/GetAccount")
}

func (n *freePlanTronNode) TRC20Balance(ctx context.Context, _, _ string) (*big.Int, error) {
	return big.NewInt(7_250_000), n.call(ctx, "/protocol.WalletSolidity/TriggerConstantContract")
}

// The treasury's custody on a free plan, as production schedules it (a run a minute, start to start), beside a scanner
// catching up that pays a transaction's outcome (80 credits) whenever its share holds one, the balance checks' share
// spent too so none spills to it: each pair of reads starts with the assets paired longest ago, so TRX and every
// listed token are kept within two runs an asset. Read in a fixed order, every pair read TRX and the same first tokens.
func TestTronCustodyKeepsEveryAssetBesideABusyScannerOnAFreePlan(t *testing.T) {
	testutil.Budget(t)
	const scale = 30
	for _, tokens := range []int{7, 15} {
		t.Run(fmt.Sprintf("TRX and %d tokens", tokens), func(t *testing.T) {
			f := seedNetwork(t, tronFamily)
			f.scanThrough(t, 100+TronBackendLagBlocks, nil)
			for index := range tokens - 1 {
				f.addToken(t, fmt.Sprintf(`{"contract_address":"TBudgetToken%d"}`, index), "active")
			}
			clock := &scaledClock{start: time.Now(), base: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), scale: scale}
			pacer := credits.NewPacerOn(clock.now, clock.sleep, 0)
			pacer.SetPlan(true, credits.DefaultPerSecond)
			for waited := time.Duration(0); waited < 5*time.Second; {
				before := clock.now()
				if err := pacer.Wait(credits.BalanceCheck(context.Background()),
					"/protocol.WalletSolidity/GetAccount"); err != nil {
					t.Fatal(err)
				}
				waited = clock.now().Sub(before)
			}
			node := &freePlanTronNode{clock: clock, pacer: pacer}
			stop := make(chan struct{})
			var scanner sync.WaitGroup
			scanner.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if err := pacer.Wait(context.Background(), credits.InfoByIDMethod); err != nil {
						t.Errorf("the scanner's info: %v", err)
						return
					}
				}
			})
			defer func() { close(stop); scanner.Wait() }()

			assets := 1 + tokens
			bound := 2 * assets
			kept := func() (count int) {
				if err := f.db.Raw(`SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?`, f.networkID).Row().
					Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			// A pool, as the binary connects: a statement its run's end cancels closes only its own connection.
			runtime := testutil.RuntimeRoleDB(t, f.db)
			reader, err := NewTron(runtime, f.networkID, node)
			if err != nil {
				t.Fatal(err)
			}
			task := reader.Task()
			cycle := clock.real(*task.CycleDelay)
			task.Timeout, task.CycleDelay = clock.real(task.Timeout), &cycle
			var mu sync.Mutex
			var starts []time.Time
			run := task.Do
			task.Do = func(ctx context.Context) error {
				mu.Lock()
				starts = append(starts, clock.now())
				mu.Unlock()
				return run(ctx)
			}
			scheduler, err := gocron.NewScheduler()
			if err != nil {
				t.Fatal(err)
			}
			if err := tasks.Schedule(scheduler, runtime, task); err != nil {
				t.Fatal(err)
			}
			scheduler.Start()
			for {
				time.Sleep(cycle / 4)
				mu.Lock()
				runs := len(starts)
				mu.Unlock()
				// Three gaps at least, to measure the cadence by.
				if runs > bound || runs > 3 && kept() == assets {
					break
				}
			}
			if err := scheduler.Shutdown(); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			var gaps []time.Duration
			for index := 1; index < len(starts); index++ {
				gaps = append(gaps, starts[index].Sub(starts[index-1]))
			}
			slices.Sort(gaps)
			t.Logf("TRX and %d tokens beside a busy scanner: %d of %d assets kept after %d runs; bound %d runs",
				tokens, kept(), assets, len(starts), bound)
			if len(gaps) < 2 {
				t.Fatalf("%d runs started, too few to measure their cadence", len(starts))
			}
			if median := gaps[len(gaps)/2]; (median - time.Minute).Abs() > time.Minute/10 {
				t.Fatalf("%d runs started a median %v apart, want production's minute", len(starts), median)
			}
			if kept() != assets {
				t.Fatalf("%d of %d assets kept after %d runs, want every one within %d", kept(), assets, len(starts),
					bound)
			}
		})
	}
}
