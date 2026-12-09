package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// Its own fiatless_runtime pool, as each replica has.
func (f *outboundFixture) runtimePool(t *testing.T) *gorm.DB {
	t.Helper()
	pool, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("log in as fiatless_runtime: %v", err)
	}
	t.Cleanup(func() {
		if raw, err := pool.DB(); err == nil {
			_ = raw.Close()
		}
	})
	return pool
}

// A replica of the consolidation lane with the production worker configuration.
func (f *outboundFixture) sweepReplica(t *testing.T, node Node) *Worker {
	t.Helper()
	store, err := NewStore(f.runtimePool(t))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(store, node, &stubFees{rate: 10}, f.sweepSigner(t),
		SweepSettings{}.SweepWorkerConfig(f.blockchainID))
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

type switchNode struct{ current Node }

func (n *switchNode) SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error) {
	return n.current.SendRaw(ctx, wire)
}

func (n *switchNode) TestMempoolAccept(ctx context.Context, wire []byte) (string, error) {
	return n.current.TestMempoolAccept(ctx, wire)
}

// Core's -26 at its mempool floor, as NodeRPC classifies it.
func floorRefusal() *stubNode {
	return &stubNode{outcome: SendRejected,
		err: &chainbitcoin.RPCError{Code: -26, Message: "mempool min fee not met, 2240 < 2464"}}
}

// Replica A's node: its call outlives A's lease, replica B's tick runs meanwhile, and A's copy is refused last.
type slowRefusingNode struct {
	lapse, startB func()
	bInSend       <-chan struct{}
}

func (n *slowRefusingNode) SendRaw(ctx context.Context, _ []byte) (SendOutcome, string, error) {
	n.lapse()
	n.startB()
	select {
	case <-n.bInSend:
	case <-time.After(30 * time.Second):
		return SendAmbiguous, "", errors.New("replica B never sent")
	}
	return floorRefusal().SendRaw(ctx, nil)
}

func (n *slowRefusingNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// Replica B's node takes the bytes once the test lets it, then evicts them: every later send meets its floor.
type takingNode struct {
	entered, release chan struct{}
	calls            int
}

func (n *takingNode) SendRaw(ctx context.Context, _ []byte) (SendOutcome, string, error) {
	n.calls++
	if n.calls > 1 {
		return floorRefusal().SendRaw(ctx, nil)
	}
	close(n.entered)
	select {
	case <-n.release:
		return SendAccepted, "", nil
	case <-ctx.Done():
		return SendAmbiguous, "", ctx.Err()
	}
}

func (n *takingNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// Another replica's tick runs while this send is in flight inside its lease; then the node refuses.
type busyRefusingNode struct{ during func() }

func (n *busyRefusingNode) SendRaw(ctx context.Context, _ []byte) (SendOutcome, string, error) {
	n.during()
	return floorRefusal().SendRaw(ctx, nil)
}

func (n *busyRefusingNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// What the run waits on is over: a signing run's lease lapsed, a broadcast run's resend is due.
func (f *outboundFixture) timePasses(t *testing.T, runID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE bitcoin_sweep_runs
		   SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute'
		 WHERE id = ? AND status = 'signing'`, runID)
	f.rebroadcastDue(t, runID)
}

func (f *outboundFixture) attemptTally(t *testing.T, runID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*) FILTER (WHERE status = 'rejected') || ' rejected, ' ||
		       count(*) FILTER (WHERE status = 'ambiguous') || ' ambiguous, ' ||
		       count(*) FILTER (WHERE status = 'accepted') || ' accepted'
		  FROM bitcoin_sweep_broadcast_attempts WHERE run_id = ?`, runID)
}

type sweepVersion struct {
	TxID        string `gorm:"column:txid"`
	TreasurySat int64  `gorm:"column:treasury_sat"`
	FeeSat      int64  `gorm:"column:fee_sat"`
}

func (f *outboundFixture) onlyVersion(t *testing.T, runID uuid.UUID) sweepVersion {
	t.Helper()
	var versions []sweepVersion
	if err := f.db.Raw(`SELECT txid, treasury_sat, fee_sat FROM bitcoin_sweep_intents WHERE run_id = ?`,
		runID).Scan(&versions).Error; err != nil || len(versions) != 1 {
		t.Fatalf("run %s has %d versions (%v), want one", runID, len(versions), err)
	}
	return versions[0]
}

// Opens a run and drives it until it retires because the node refused every send.
func (f *outboundFixture) retiredEverySendRefused(t *testing.T, replica *Worker) (uuid.UUID, []consolidationCoin) {
	t.Helper()
	ctx, settings := context.Background(), f.sweepSettings()
	if err := replica.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open: %v", err)
	}
	runID := uuid.MustParse(f.scalar(t, `
		SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ? AND status = 'queued'`, f.blockchainID))
	var coins []consolidationCoin
	for cycle := 0; f.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, runID) != "failed"; cycle++ {
		if cycle > 30 {
			t.Fatal("a run every send of which was refused never retired")
		}
		_ = replica.SweepNext(ctx, settings)
		if coins == nil {
			coins = f.reservedCoins(t)
		}
		f.timePasses(t, runID)
	}
	if got := f.scalar(t, `SELECT failure_code FROM bitcoin_sweep_runs WHERE id = ?`, runID); got != sweepEverySendRefused {
		t.Fatalf("the run retired as %s, want %s", got, sweepEverySendRefused)
	}
	return runID, coins
}

// The confirmation worker and the UTXO ingester, as fiatless_runtime, until both are idle.
func (f *outboundFixture) drainAsRuntime(t *testing.T, runtime *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	processor, err := confirmationworker.NewProcessor(runtime, "sweep-landing")
	if err != nil {
		t.Fatal(err)
	}
	ingester, err := bitcoinutxo.NewIngester(runtime, f.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		for pass := 0; ; pass++ {
			err := processor.ProcessNext(ctx, f.blockchainID, chainbitcoin.Stream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				break
			}
			if err != nil || pass > 20 {
				t.Fatalf("confirmation pass %d: %v", pass, err)
			}
		}
		for pass := 0; pass < 5; pass++ {
			if _, err := ingester.RunOnce(ctx); err != nil {
				t.Fatalf("ingest: %v", err)
			}
		}
	}
}

// What the ledger posted for one transaction, in satoshi.
func (f *outboundFixture) postedFor(t *testing.T, txid string) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE(sum(CASE posting.direction WHEN 'credit' THEN 1 ELSE -1 END *
		                    (posting.amount * 100000000)::bigint), 0)::text || ' sat (' ||
		       count(*) FILTER (WHERE posting.direction = 'debit') || ' debits, ' ||
		       count(*) FILTER (WHERE posting.direction = 'credit') || ' credits)'
		  FROM ledger_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.tx_id = ?`, txid)
}

// A Count needs a settled reading; the empty reason is one.
func (f *outboundFixture) custodyAt(t *testing.T, position int64) string {
	t.Helper()
	var reason string
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		evaluation, err := treasurycustody.Evaluate(
			tx, confirmationworker.PostingPaths(), f.blockchainID, f.assetID, position, "")
		reason = evaluation.Reason
		return err
	}); err != nil {
		t.Fatalf("evaluate the treasury at %d: %v", position, err)
	}
	return reason
}

// A late refusal never stands over another replica's accepted resend, on the last attempt or an early one.
func TestALostAcceptanceNeverGivesTheCoinsBack(t *testing.T) {
	t.Parallel()
	for _, race := range []int{1, 20} {
		t.Run("on attempt "+strconv.Itoa(race), func(t *testing.T) {
			f := newOutboundFixture(t)
			ctx, settings := context.Background(), f.sweepSettings()
			f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
			f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
			nodeA := &switchNode{current: floorRefusal()}
			replicaA := f.sweepReplica(t, nodeA)
			if err := replicaA.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
				t.Fatalf("open: %v", err)
			}
			runID := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
				f.blockchainID))
			for cycle := 1; cycle < race; cycle++ {
				if err := replicaA.SweepNext(ctx, settings); !errors.Is(err, ErrSweepNotSent) {
					t.Fatalf("cycle %d returned %v, want the floor refusal", cycle, err)
				}
				f.timePasses(t, runID)
			}

			taking := &takingNode{entered: make(chan struct{}), release: make(chan struct{})}
			replicaB := f.sweepReplica(t, taking)
			doneB := make(chan error, 1)
			nodeA.current = &slowRefusingNode{bInSend: taking.entered,
				lapse:  func() { f.timePasses(t, runID) },
				startB: func() { go func() { doneB <- replicaB.SweepNext(ctx, settings) }() }}
			errA := replicaA.SweepNext(ctx, settings)
			close(taking.release)
			select {
			case errB := <-doneB:
				t.Logf("replica A returned %v, replica B %v", errA, errB)
			case <-time.After(time.Minute):
				t.Fatal("replica B never finished its tick")
			}
			if errA != nil {
				t.Fatalf("replica A's tick failed with %v; a send answered after its lease clears by itself", errA)
			}
			if got, want := f.attemptTally(t, runID),
				fmt.Sprintf("%d rejected, 1 ambiguous, 1 accepted", race-1); got != want {
				t.Fatalf("attempts after the race: %s, want %s: a late refusal stood over the node's acceptance", got, want)
			}

			nodeA.current = floorRefusal()
			for cycle := 0; cycle < f.maxSweepAttempts(t, runID)+3; cycle++ {
				f.timePasses(t, runID)
				_ = replicaA.SweepNext(ctx, settings)
				if got := f.sweepState(t, runID); strings.HasPrefix(got, "failed") || !strings.HasSuffix(got, "/2") {
					t.Fatalf("cycle %d: the run is %s; the node took its bytes, so its coins must stay held", cycle, got)
				}
			}

			version := f.onlyVersion(t, runID)
			coins := f.reservedCoins(t)
			f.landVersion(t, version.TxID, coins, version.TreasurySat)
			f.timePasses(t, runID)
			if err := replicaA.SweepNext(ctx, settings); err != nil {
				t.Fatalf("adopt the landing: %v", err)
			}
			if err := replicaA.LinkSweeps(ctx, settings); err != nil {
				t.Fatalf("link: %v", err)
			}
			f.drainAsRuntime(t, f.runtimePool(t))
			if err := replicaA.SettleSweeps(ctx, settings); err != nil {
				t.Fatalf("settle: %v", err)
			}
			if got, want := f.postedFor(t, version.TxID),
				fmt.Sprintf("-%d sat (2 debits, 1 credits)", version.FeeSat); got != want {
				t.Fatalf("the landing posted %s, want %s", got, want)
			}
			if got := f.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, runID); got != "confirmed" {
				t.Fatalf("the run is %s once its version landed, want confirmed", got)
			}
			if got := f.custodyAt(t, 99); got != "" {
				t.Fatalf("the treasury is %q after the landing, want a settled reading", got)
			}
		})
	}
}

// Only a send that outlived its worker's lease is closed: inside the lease the worker records its own answer.
func TestASendInsideItsLeaseIsLeftToItsWorker(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx, settings := context.Background(), f.sweepSettings()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	nodeB := &stubNode{outcome: SendAccepted}
	replicaB := f.sweepReplica(t, nodeB)
	var errB error
	replicaA := f.sweepReplica(t, &busyRefusingNode{during: func() { errB = replicaB.SweepNext(ctx, settings) }})
	if err := replicaA.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open: %v", err)
	}
	runID := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		f.blockchainID))

	if err := replicaA.SweepNext(ctx, settings); !errors.Is(err, ErrSweepNotSent) {
		t.Fatalf("replica A returned %v, want its own send's refusal", err)
	}
	if errB != nil || nodeB.calls != 0 {
		t.Fatalf("replica B's tick returned %v after %d sends, want nothing done", errB, nodeB.calls)
	}
	if got := f.attemptTally(t, runID); got != "1 rejected, 0 ambiguous, 0 accepted" {
		t.Fatalf("attempts = %s, want the refusal its worker recorded", got)
	}
}

// A retired run's version that lands anyway is linked once its spend is ingested, and its credit posts.
func TestARetiredRunsVersionThatLandsAnywayIsCredited(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx, settings := context.Background(), f.sweepSettings()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	replica := f.sweepReplica(t, floorRefusal())
	runID, coins := f.retiredEverySendRefused(t, replica)
	version := f.onlyVersion(t, runID)

	f.landVersion(t, version.TxID, coins, version.TreasurySat)
	// Detected only: its coins are not yet recorded spent, so there is nothing to link and nothing failed.
	if err := replica.LinkSweeps(ctx, settings); err != nil {
		t.Fatalf("link at detection: %v", err)
	}
	runtime := f.runtimePool(t)
	f.drainAsRuntime(t, runtime)
	if err := replica.LinkSweeps(ctx, settings); err != nil {
		t.Fatalf("link: %v", err)
	}
	f.drainAsRuntime(t, runtime)

	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(run_id::text, ','), 'none') FROM bitcoin_sweep_transaction_links
		 WHERE tx_hash = ? AND is_treasury`, version.TxID); got != runID.String() {
		t.Fatalf("the landed version's treasury link names run %s, want the retired run %s", got, runID)
	}
	if got, want := f.postedFor(t, version.TxID),
		fmt.Sprintf("-%d sat (2 debits, 1 credits)", version.FeeSat); got != want {
		t.Fatalf("the landing posted %s, want %s: the treasury credit is lost", got, want)
	}
	if got := f.custodyAt(t, 99); got != "" {
		t.Fatalf("the treasury is %q after the landing was credited, want a settled reading", got)
	}
}

// The next run over the same coins at the same rate signs the same bytes; that live run takes the link.
func TestTheLiveRunThatSignedTheSameBytesTakesTheLink(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx, settings := context.Background(), f.sweepSettings()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	node := &switchNode{current: floorRefusal()}
	replica := f.sweepReplica(t, node)
	retired, _ := f.retiredEverySendRefused(t, replica)

	node.current = &stubNode{outcome: SendAccepted}
	if err := replica.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open the next run: %v", err)
	}
	if err := replica.SweepNext(ctx, settings); err != nil {
		t.Fatalf("the next run: %v", err)
	}
	live := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ? AND id <> ?`,
		f.blockchainID, retired))
	version := f.onlyVersion(t, live)
	if f.onlyVersion(t, retired).TxID != version.TxID {
		t.Fatal("the next run signed other bytes; the test needs the same ones")
	}
	// Confirmed and ingested before any link: the live run's intent was not yet visible when the cursor confirmed it.
	f.observeConsolidation(t, version.TxID, f.reservedCoins(t), version.TreasurySat, version.FeeSat)
	if err := replica.LinkSweeps(ctx, settings); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := replica.SettleSweeps(ctx, settings); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(run_id::text, ','), 'none') FROM bitcoin_sweep_transaction_links
		 WHERE tx_hash = ? AND is_treasury`, version.TxID); got != live.String() {
		t.Fatalf("the treasury link names run %s, want the live run %s", got, live)
	}
	if got := f.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, live); got != "confirmed" {
		t.Fatalf("the live run is %s, want confirmed", got)
	}
}

// A malleated twin that replaces a linked version in a reorg retires the run instead of settling it.
func TestAMalleatedTwinRetiresTheRunWhoseVersionItReplaced(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx, settings := context.Background(), f.sweepSettings()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	replica := f.sweepReplica(t, &stubNode{outcome: SendAccepted})
	if err := replica.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := replica.SweepNext(ctx, settings); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	runID := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		f.blockchainID))
	version, coins := f.onlyVersion(t, runID), f.reservedCoins(t)

	detected := f.landVersion(t, version.TxID, coins, version.TreasurySat)
	if err := replica.LinkSweeps(ctx, settings); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := f.rewind(t, detected); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	twin := strings.Repeat("5e", 32)
	f.landVersion(t, twin, coins, version.TreasurySat)
	f.drainAsRuntime(t, f.runtimePool(t))

	if err := replica.SettleSweeps(ctx, settings); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if err := replica.SweepNext(ctx, settings); err != nil {
		t.Fatalf("the execute task's tick: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || COALESCE(failure_code, '-') FROM bitcoin_sweep_runs WHERE id = ?`,
		runID); got != "failed/"+sweepCoinsSpentElsewhere {
		t.Fatalf("the run is %s, want failed/%s: none of its versions is on chain", got, sweepCoinsSpentElsewhere)
	}
	if got := f.custodyAt(t, 99); got != "" {
		t.Fatalf("the treasury is %q after the twin landed, want a settled reading the Count can credit", got)
	}
}
