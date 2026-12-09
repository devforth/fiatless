package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// From now on fork a carries payload at position, up to tip; blocks already written keep theirs.
func (n *forkingNode[O]) carry(position, tip uint64, payload ...O) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.at["a"], n.payload, n.tip = position, payload, tip
}

// One outside multi-send paying to n times 1 unit of the listed token.
func dustPayment(f evmCustomers, to string, n int) chainevm.Observation {
	return dustTo(f, slices.Repeat([]string{to}, n))
}

// One outside multi-send paying each address 1 unit of the listed token.
func dustTo(f evmCustomers, addresses []string) chainevm.Observation {
	logs := make([]chainevm.LogObservation, 0, len(addresses))
	for index, to := range addresses {
		logs = append(logs, erc20TransferLog(uint64(index), f.contract, f.caller, to, 1))
	}
	return chainevm.Observation{From: f.stranger, To: new(f.caller), ValueAtomic: "0", Logs: logs,
		TxHash: fmt.Sprintf("0x%064x", 0xd057), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
}

// A payment's state and its chain-effect postings: roots, the distinct effects they post, their reversals and the
// reversals of those.
type postedPayment struct {
	State                                string
	Roots, Effects, Reversals, Reapplied int64
}

func postedFor(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, hash string) postedPayment {
	t.Helper()
	var row postedPayment
	if err := db.Raw(`
		SELECT payment.state, count(root.id) AS roots, count(DISTINCT root.chain_effect_id) AS effects,
		       count(reversal.id) AS reversals, count(reapplied.id) AS reapplied
		  FROM chain_transactions AS payment
		  LEFT JOIN chain_events AS event ON event.chain_transaction_id = payment.id
		  LEFT JOIN chain_effects AS effect ON effect.event_id = event.id
		  LEFT JOIN ledger_postings AS root ON root.chain_effect_id = effect.id
		  LEFT JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = root.id
		  LEFT JOIN ledger_postings AS reapplied ON reapplied.reverses_posting_id = reversal.id
		 WHERE payment.blockchain_id = ? AND payment.tx_hash = ?
		 GROUP BY payment.state`, blockchainID, hash).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// A confirmation run as the EVM task makes it.
func evmConfirmation(processor *Processor, blockchainID uuid.UUID) func() (DrainResult, error) {
	return func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultConfirmationTimeout)
		defer cancel()
		return Drain(ctx, processor, blockchainID, chainevm.Stream, runtimeconfig.DefaultConfirmationDrainMaxTransactions)
	}
}

// Runs until done holds; a run that ends in an error fails the test. Returns each run's result.
func confirmWithin(t *testing.T, run func() (DrainResult, error), runs int, done func() bool) []DrainResult {
	t.Helper()
	var report []string
	var results []DrainResult
	for attempt := 1; attempt <= runs; attempt++ {
		started := time.Now()
		result, err := run()
		results = append(results, result)
		report = append(report, fmt.Sprintf("run %d: %s, %+v, err %.400v", attempt,
			time.Since(started).Round(time.Millisecond), result, err))
		if err != nil {
			t.Fatalf("a confirmation run failed: %s", strings.Join(report, "; "))
		}
		if done() {
			t.Logf("confirmed: %s", strings.Join(report, "; "))
			return results
		}
	}
	t.Fatalf("not confirmed after %d runs: %s", runs, strings.Join(report, "; "))
	return nil
}

// A payment split into thousands of transfers posts in one write that may outlast the 4 s EVM run by its lease, and the
// deposit to another customer in the next block posts behind it. Of a token the address did not ask for, it posts
// nothing and its incident holds the whole amount. Split among thousands of customers, it posts each transfer once;
// among 10,000 who did not ask for it, it is written in the run that reads it and raises each its own incident.
func TestADustPaymentAndTheDepositBehindItPostInsideTheEVMRuns(t *testing.T) {
	testutil.Budget(t)
	dustPaymentAndTheDepositBehindIt(t)
}

// The per-commit copy, at dustCount's 20 transfers or customers: each posted once, or held by its incidents.
func TestADustPaymentAndTheDepositBehindItPostEachTransferOnce(t *testing.T) {
	t.Parallel()
	dustPaymentAndTheDepositBehindIt(t)
}

func dustPaymentAndTheDepositBehindIt(t *testing.T) {
	t.Helper()
	for _, to := range []string{"customer", "treasury", "unrequested", "customers", "unrequested customers"} {
		t.Run(to, func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			n := dustCount(9000)
			target := f.customerA
			var unrequested uuid.UUID
			var dust chainevm.Observation
			scannerRuns := 6
			switch to {
			case "treasury":
				target = f.treasury
				mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
					VALUES (?, ?, 5)`, f.blockchainID, f.token)
			case "unrequested":
				target, unrequested = seedEtherOnlyCustomer(t, f)
			case "customers":
				n = dustCount(3000)
				dust = dustTo(f, seedCustomers(t, f, "c6", n, f.native, f.token))
			case "unrequested customers":
				n, scannerRuns = dustCount(10000), 1
				dust = dustTo(f, seedCustomers(t, f, "c7", n, f.native))
				// Production's autovacuum keeps statistics on the customers; the payment itself is fresh.
				mustExec(t, f.db, `ANALYZE`)
			}
			if dust.Logs == nil {
				dust = dustPayment(f, target, n)
			}
			deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
				Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
				TxHash: fmt.Sprintf("0x%064x", 0x9090), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
			node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
				payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
				started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
			_, run := bscScanner(t, f, node)
			node.move("a", 12)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, scannerRuns, run, bscLeaseWait)
			node.carry(13, 15, deposit)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
			if to == "treasury" {
				// Production's autovacuum keeps statistics; without any, the branch plans a probe per pair of effects.
				mustExec(t, f.db, `ANALYZE chain_transactions, chain_events, chain_effects, chain_blocks`)
			}
			processor, err := NewProcessor(runtimeConnection(t, f.db), "dust-confirmation")
			if err != nil {
				t.Fatal(err)
			}
			confirmWithin(t, evmConfirmation(processor, f.blockchainID), 2, func() bool {
				return postedFor(t, f.db, f.blockchainID, dust.TxHash).State == "confirmed" &&
					postedFor(t, f.db, f.blockchainID, deposit.TxHash).State == "confirmed"
			})
			posted := int64(n)
			if to == "unrequested" {
				posted = 0
				var held int64
				if err := f.db.Raw(`SELECT count(*) FROM unrequested_arrival_incidents
					WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open' AND amount = ? / 1e6`,
					unrequested, f.token, n).Row().Scan(&held); err != nil {
					t.Fatal(err)
				}
				if held != 1 {
					t.Fatalf("%d open incidents hold the %d unrequested transfers, want one holding them all", held, n)
				}
			}
			if to == "unrequested customers" {
				posted = 0
				raised := unitIncidents(t, f.db, f.blockchainID, f.token)
				if raised.Open != int64(n) || raised.Unit != int64(n) || raised.Closed != 0 {
					t.Fatalf("incidents %+v, want %d open, each holding its 1 unit", raised, n)
				}
				// The raise pass counts as the confirmation did: nothing is stale, so nothing moves.
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := depositrecon.RaiseArrivals(ctx, runtimeConnection(t, f.db), f.blockchainID); err != nil {
					t.Fatalf("the raise pass after the payment: %v", err)
				}
				if after := unitIncidents(t, f.db, f.blockchainID, f.token); after != raised {
					t.Fatalf("the raise pass moved the incidents from %+v to %+v", raised, after)
				}
			}
			if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.Roots != posted || got.Effects != posted {
				t.Fatalf("the dust payment posted %+v, want %d effects each once", got, posted)
			}
			if got := postedFor(t, f.db, f.blockchainID, deposit.TxHash); got.Roots != 1 || got.Effects != 1 {
				t.Fatalf("the deposit behind it posted %+v, want its one effect once", got)
			}
		})
	}
}

// The full block's 600 deposits confirm, each run reaching at least half its transaction limit inside the 4 s EVM run.
func TestAnHonestFullBlockConfirmsWellInsideTheEVMRuns(t *testing.T) {
	testutil.Budget(t)
	f, traffic := honestFullBlock(t)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12}, payload: traffic,
		stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "honest-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	var confirmed, postings int64
	results := confirmWithin(t, evmConfirmation(processor, f.blockchainID), 12, func() bool {
		if err := f.db.Raw(`
			SELECT count(*) FILTER (WHERE payment.state = 'confirmed'),
			       (SELECT count(*) FROM ledger_postings WHERE blockchain_id = ?)
			  FROM chain_transactions AS payment WHERE payment.blockchain_id = ?`, f.blockchainID, f.blockchainID).
			Row().Scan(&confirmed, &postings); err != nil {
			t.Fatal(err)
		}
		return confirmed == 600
	})
	if postings != 600 {
		t.Fatalf("the 600 deposits posted %d times, want once each", postings)
	}
	// The race detector slows the Go side several times over; there the block need only confirm.
	if raceDetector {
		return
	}
	for index, result := range results[:len(results)-1] {
		if result.Processed < runtimeconfig.DefaultConfirmationDrainMaxTransactions/2 {
			t.Fatalf("run %d of %d: %+v, want at least half of its %d confirmations inside the run",
				index+1, len(results), result, runtimeconfig.DefaultConfirmationDrainMaxTransactions)
		}
	}
}

// A TRC-20 multi-send to a customer who asked for the token posts each transfer inside Tron's 60 s confirmation runs.
func TestATRC20MultiSendToACustomerPostsInsideTheTronConfirmationRuns(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	n := dustCount(40000)
	hash := writeTronMultiSend(t, f, slices.Repeat([]string{f.topics["t1"]}, n))
	processor, err := NewProcessor(runtimeConnection(t, f.db), "tron-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	// As Tron's runtime runs it: 60 s, at most 200 transactions.
	confirmWithin(t, func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return Drain(ctx, processor, f.blockchainID, chaintron.Stream, 200)
	}, 2, func() bool { return postedFor(t, f.db, f.blockchainID, hash).State == "confirmed" })
	if got := postedFor(t, f.db, f.blockchainID, hash); got.Roots != int64(n) || got.Effects != int64(n) {
		t.Fatalf("the multi-send posted %+v, want each of its %d effects once", got, n)
	}
}

// A reorg takes back every posting of a confirmed dust payment inside the scanner's rewind, which must not halt the
// network, and its re-inclusion applies each again: every effect ends posted, reversed and reapplied once.
func TestAPostedDustPaymentRevertsAndReappliesInsideTheEVMRuns(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	n := dustCount(9000)
	dust := dustPayment(f, f.customerA, n)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
		payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "dust-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 2, func() bool {
		return postedFor(t, f.db, f.blockchainID, dust.TxHash).Roots == int64(n)
	})
	node.move("b", 16)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 15, 6, run, bscLeaseWait)
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 2, func() bool {
		return postedFor(t, f.db, f.blockchainID, dust.TxHash).Reapplied == int64(n)
	})
	if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "confirmed" || got.Roots != int64(n) ||
		got.Effects != int64(n) || got.Reversals != int64(n) || got.Reapplied != int64(n) {
		t.Fatalf("the re-included dust payment: %+v, want each of its %d effects posted, reversed and reapplied once",
			got, n)
	}
}

// Posting a payment, taking it back in a rewind and applying it again take as many statements for 450 transfers as
// for 20.
func TestAPaymentsPostingsTakeStatementsThatDoNotGrowWithIt(t *testing.T) {
	t.Parallel()
	counts := map[int][3]int{}
	for _, n := range []int{20, 450} {
		f := seedEVMCustomersOn(t, "97")
		session, statements := testutil.CaptureSQL(runtimeConnection(t, f.db))
		dust := dustPayment(f, f.customerA, n)
		node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
			payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
			started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
		scanner, _ := bscScannerOn(t, session, f, node)
		processor, err := NewProcessor(session, "statement-count")
		if err != nil {
			t.Fatal(err)
		}
		// The late work's turn comes by the clock (lateWorkShare), not by the payment's size: kept out of the count.
		processor.lateTurn = map[uuid.UUID]time.Time{f.blockchainID: time.Now().Add(time.Hour)}
		drain := func() {
			if _, err := scan.Drain(context.Background(), scanner, 32); err != nil {
				t.Fatal(err)
			}
		}
		taken := func(step func() error) []string {
			before := len(*statements)
			if err := step(); err != nil {
				t.Fatalf("%d transfers: %v", n, err)
			}
			return slices.Clone((*statements)[before:])
		}
		confirm := func() error { return processor.ProcessNext(context.Background(), f.blockchainID, chainevm.Stream) }
		node.move("a", 15)
		drain()
		posted := taken(confirm)
		node.move("b", 16)
		rewound := taken(func() error {
			result, err := scanner.RunOnce(context.Background())
			if err == nil && result.Outcome != scan.OutcomeRewound {
				err = fmt.Errorf("the reorg step: %+v", result)
			}
			return err
		})
		drain()
		reapplied := taken(confirm)
		if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.Reapplied != int64(n) {
			t.Fatalf("%d transfers: %+v, want each reapplied", n, got)
		}
		// JIT compiled the treasury branch's plans for longer than they ran.
		for _, confirmation := range [][]string{posted, reapplied} {
			if !slices.Contains(confirmation, "SET LOCAL jit = off") {
				t.Fatalf("%d transfers: a confirmation of %d statements planned with JIT", n, len(confirmation))
			}
		}
		counts[n] = [3]int{len(posted), len(rewound), len(reapplied)}
	}
	if counts[20] != counts[450] {
		t.Fatalf("statements to post, take back and reapply: %v for 20 transfers, %v for 450", counts[20], counts[450])
	}
}

// Waits until a cut write's session has let its claim go: a statement waiting on a lock keeps its locks until it wakes.
func waitUntilClaimable(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, hash string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var free int64
		if err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Raw(`SELECT count(*) FROM (SELECT id FROM chain_transactions
				WHERE blockchain_id = ? AND tx_hash = ? FOR UPDATE SKIP LOCKED) AS claimable`,
				blockchainID, hash).Row().Scan(&free)
		}); err != nil {
			t.Fatal(err)
		}
		if free == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the cut write never let its claim go")
}

// A shutdown stops a write, a write held past its lease is cut and named as the database's, and a write the run's end
// catches midway finishes inside its lease without failing the run: through all of it and a restart, every effect
// posts once.
func TestEveryDustEffectPostsOnceAcrossACutWriteAShutdownAndARestart(t *testing.T) {
	f := seedEVMCustomersOn(t, "97")
	const n = 50
	dust := dustPayment(f, f.customerA, n)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, ?, 'active', '{}', now(), now())`, f.blockchainID, f.token)
	// The write waits on the token's account while another session holds it.
	hold := func() func() {
		holder := f.db.Begin()
		if err := holder.Exec(`SELECT 1 FROM ledger_accounts WHERE chain_asset_id = ? FOR UPDATE`,
			f.token).Error; err != nil {
			t.Fatal(err)
		}
		return func() { holder.Rollback() }
	}
	unposted := func(step string) {
		t.Helper()
		if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "detected" || got.Roots != 0 {
			t.Fatalf("after %s: %+v, want the payment detected with nothing posted", step, got)
		}
	}
	processor, err := NewProcessor(runtimeConnection(t, f.db), "cut-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	processor.writeLease = time.Second

	release := hold()
	ctx, shutdown := context.WithTimeout(context.Background(), time.Minute)
	stopped := make(chan error, 1)
	go func() { stopped <- processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream) }()
	waitForBlockedSession(t, f.db)
	shutdown()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrWriteInterrupted) {
			t.Fatalf("a shutdown midway through the write returned %v, want it cancelled and not named a slow write", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a shutdown did not stop the write")
	}
	release()
	waitUntilClaimable(t, f.db, f.blockchainID, dust.TxHash)
	unposted("a shutdown")

	release = hold()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	err = processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream)
	cancel()
	if !errors.Is(err, ErrWriteInterrupted) || !strings.Contains(err.Error(), "not the node") {
		t.Fatalf("a write held past its lease returned %v, want it cut and named as the database's", err)
	}
	release()
	waitUntilClaimable(t, f.db, f.blockchainID, dust.TxHash)
	unposted("a cut write")

	processor.writeLease = time.Minute
	release = hold()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	deadline, _ := ctx.Deadline()
	go func() {
		time.Sleep(time.Until(deadline) + 300*time.Millisecond)
		release()
	}()
	result, err := Drain(ctx, processor, f.blockchainID, chainevm.Stream,
		runtimeconfig.DefaultConfirmationDrainMaxTransactions)
	cancel()
	if err != nil || result.Processed != 1 {
		t.Fatalf("a write that finished inside its lease after the run: %+v, %v; want it confirmed, the run not failed",
			result, err)
	}

	restarted, err := NewProcessor(runtimeConnection(t, f.db), "restarted-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	confirmWithin(t, evmConfirmation(restarted, f.blockchainID), 1, func() bool { return true })
	if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "confirmed" || got.Roots != n ||
		got.Effects != n || got.Reversals != 0 {
		t.Fatalf("after the cuts and a restart: %+v, want each of the %d effects posted once", got, n)
	}
}

// A write its lease cut is written again under twice the lease, so a cost above the lease (a database farther away, a
// lock held longer) no longer cuts it on every try: held 4 s, a write cut at its 2 s lease (3 s with the run's) commits
// under 4 s (5 s).
func TestAConfirmationCutAtItsLeaseIsWrittenAgainUnderTwiceTheLease(t *testing.T) {
	testutil.Budget(t)
	f := seedEVMCustomersOn(t, "97")
	dust := dustPayment(f, f.customerA, 5)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, ?, 'active', '{}', now(), now())`, f.blockchainID, f.token)
	// The write waits on the token's account while another session holds it, for hold.
	held := func(hold time.Duration) {
		holder := f.db.Begin()
		if err := holder.Exec(`SELECT 1 FROM ledger_accounts WHERE chain_asset_id = ? FOR UPDATE`,
			f.token).Error; err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(hold, func() { holder.Rollback() })
	}
	processor, err := NewProcessor(runtimeConnection(t, f.db), "grown-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	processor.writeLease = 2 * time.Second
	process := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream)
	}

	held(4 * time.Second)
	if err := process(); !errors.Is(err, ErrWriteInterrupted) || !strings.Contains(err.Error(), "under a 4s lease") {
		t.Fatalf("a write held past its 2s lease returned %v, want it cut, naming the 4s lease its next write gets", err)
	}
	waitUntilClaimable(t, f.db, f.blockchainID, dust.TxHash)
	held(4 * time.Second)
	if err := process(); err != nil {
		t.Fatalf("the write again, held 4 s, from a run of 1 s under a 4 s lease: %v; want it confirmed", err)
	}
	if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "confirmed" || got.Roots != 5 {
		t.Fatalf("after the write under twice the lease: %+v, want the 5 effects posted", got)
	}
}

// The grown lease stops at the scanner's reorg fence wait: a confirmation holds the checkpoint shared, so a write grown
// past it would keep a reorg unfenced longer than any its effects size; a write its effects size past it keeps that.
func TestAGrownConfirmationLeaseStopsAtTheReorgFenceWait(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "capped-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, grown := range []struct {
		cuts int
		want time.Duration
	}{{0, defaultWriteLease}, {1, 2 * defaultWriteLease}, {3, 8 * defaultWriteLease}, {20, scan.ReorgFenceWaitTimeout}} {
		write, cancelWrite := processor.writeContext(ctx)
		if err := write.fit(f.db, f.transactionID, grown.cuts); err != nil {
			t.Fatal(err)
		}
		cancelWrite()
		if write.lease != grown.want {
			t.Fatalf("after %d cuts the write is leased %s, want %s", grown.cuts, write.lease, grown.want)
		}
	}
	write, cancelWrite := processor.writeContext(ctx)
	defer cancelWrite()
	write.lease = 4 * scan.ReorgFenceWaitTimeout
	if err := write.fit(f.db, f.transactionID, 2); err != nil || write.lease != 4*scan.ReorgFenceWaitTimeout {
		t.Fatalf("a write sized past the fence wait, cut twice, is leased %s (%v), want its own size", write.lease, err)
	}
}

// A claim waiting behind the scanner's reorg fence ends with the run: only a write already claimed outlasts it.
func TestAClaimEndsWithTheRun(t *testing.T) {
	f := seedEVMCustomersOn(t, "97")
	dust := dustPayment(f, f.customerA, 2)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "fenced-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	fence := f.db.Begin()
	if err := fence.Exec(`SELECT 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ? FOR UPDATE`,
		f.blockchainID, chainevm.Stream).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lifted := time.AfterFunc(3*time.Second, func() { fence.Rollback() })
	started := time.Now()
	err = processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream)
	elapsed := time.Since(started)
	if lifted.Stop() {
		fence.Rollback()
	}
	if !errors.Is(err, context.DeadlineExceeded) || elapsed > 2*time.Second {
		t.Fatalf("a claim behind the fence returned %v after %s, want the run's deadline after 1s", err, elapsed)
	}
	if got := postedFor(t, f.db, f.blockchainID, dust.TxHash); got.State != "detected" || got.Roots != 0 {
		t.Fatalf("after the run: %+v, want the payment left for the next run", got)
	}
}

// An effect named twice posts, and is returned, once: a second copy would reapply a reversed posting twice.
func TestAnEffectNamedTwicePostsOnce(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	paid := f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "10000000"))
	var effect confirmedEffectRow
	if err := f.db.Raw(`
		SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id, effect.amount::text AS amount,
		       effect.kind, effect.effect_index
		  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND effect.amount > 0`, paid).Scan(&effect).Error; err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(f.db, "twice")
	if err != nil {
		t.Fatal(err)
	}
	posted, err := processor.postEffects(f.db, []confirmedEffectRow{effect, effect}, time.Now().UTC())
	var roots int64
	if err == nil {
		err = f.db.Raw(`SELECT count(*) FROM ledger_postings WHERE chain_effect_id = ?`, effect.EffectID).
			Row().Scan(&roots)
	}
	if err != nil || len(posted) != 1 || roots != 1 {
		t.Fatalf("an effect named twice: returned %d, %d postings, %v; want it posted and returned once",
			len(posted), roots, err)
	}
}

// The asset's incidents on the network: open, open at exactly 1 unit, closed, and when one last moved.
type incidentTally struct {
	Open, Unit, Closed int64
	Moved              string
}

func unitIncidents(t *testing.T, db *gorm.DB, blockchainID, asset uuid.UUID) incidentTally {
	t.Helper()
	var tally incidentTally
	if err := db.Raw(`
		SELECT count(*) FILTER (WHERE status = 'open') AS open,
		       count(*) FILTER (WHERE status = 'open' AND amount = 0.000001) AS unit,
		       count(*) FILTER (WHERE status <> 'open') AS closed, max(last_seen_at)::text AS moved
		  FROM unrequested_arrival_incidents WHERE blockchain_id = ? AND chain_asset_id = ?`, blockchainID, asset).
		Scan(&tally).Error; err != nil {
		t.Fatal(err)
	}
	return tally
}
