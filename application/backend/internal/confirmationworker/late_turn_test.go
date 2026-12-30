package confirmationworker

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// pending copies of template far from confirmed (a policy of 100,000 confirmations of their own): a dust stream's
// standing backlog, which new dust keeps as fast as it confirms.
func seedPendingStream(t *testing.T, db *gorm.DB, blockchainID, template uuid.UUID, pending int) {
	t.Helper()
	policy := uuid.New()
	mustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count,
			created_by, change_reason, activated_at)
		VALUES (?, ?, 1, 100000, 'late-turn-test', 'a backlog that never confirms', now())`,
		policy, blockchainID)
	mustExec(t, db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmation_calculated_at,
			scanner_stale, processed_position, scanner_lag, created_at, updated_at)
		SELECT gen_random_uuid(), x.blockchain_id, '0xd9' || lpad(to_hex(n), 62, '0'), x.inclusion_block_id,
		       x.inclusion_position, x.inclusion_block_hash, 'detected', true, ?, 1, 100000, 0, 100000, 0,
		       now(), false, NULL, 0, now(), now()
		  FROM chain_transactions AS x, generate_series(1, ?) AS n WHERE x.id = ?`,
		policy, pending, template)
}

// Runs the lane as DrainTask does (EVM's 4 s runs of 128 claims, again at once while behind) while the scanner reads
// the heads every 450 ms, as on BSC: each reading makes every pending transaction claimable again. arrive runs once
// the lane has been busy a second; returns the claims made, and whether done held within window after that.
func busyLane(
	t *testing.T, db *gorm.DB, processor *Processor, blockchainID uuid.UUID, stream string,
	arrive func(), done func() bool, window time.Duration,
) (int, bool) {
	t.Helper()
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readers.Go(func() {
		ticker := time.NewTicker(450 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				db.Exec(`UPDATE chain_sync_checkpoints SET node_heads_observed_at = CURRENT_TIMESTAMP,
					updated_at = CURRENT_TIMESTAMP WHERE blockchain_id = ? AND stream = ?`, blockchainID, stream)
			}
		}
	})
	defer func() { close(stop); readers.Wait() }()
	claims, started, arrived := 0, time.Now(), time.Time{}
	for arrived.IsZero() || time.Since(arrived) < window {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultConfirmationTimeout)
		result, err := Drain(ctx, processor, blockchainID, stream, runtimeconfig.DefaultConfirmationDrainMaxTransactions)
		cancel()
		if err != nil {
			t.Fatalf("a confirmation run under the pending stream: %+v, %v", result, err)
		}
		claims += result.Processed
		if arrived.IsZero() && time.Since(started) > time.Second {
			if result.Disposition == DrainCaughtUp {
				t.Fatalf("the lane caught up with the pending stream after %d claims: it was never busy", claims)
			}
			arrive()
			arrived = time.Now()
		} else if !arrived.IsZero() && done() {
			return claims, true
		}
	}
	return claims, false
}

// Under a stream of pending transactions no run ended idle, so a late credit never posted (400
// pending with BSC's heads: not in 60 s). The late work now has its turn whatever is pending, and the pending
// transactions keep theirs.
func TestTheLateWorkHasItsTurnWhilePendingTransactionsKeepTheLaneBusy(t *testing.T) {
	testutil.Budget(t)
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-turn-test")
	if err != nil {
		t.Fatal(err)
	}
	drainLateWork(t, processor, f)
	seedPendingStream(t, f.db, f.blockchainID, f.transactionID, 3000)
	claims, posted := busyLane(t, f.db, processor, f.blockchainID, lateLinkStream,
		func() { linkTransactionToLedger(t, f) },
		func() bool { return effectPosted(t, f.db, f.ownedEffectID) }, 15*time.Second)
	if !posted {
		t.Fatalf("the late credit did not post in 15 s behind 3,000 pending transactions (%d claims)", claims)
	}
	if claims < 256 {
		t.Fatalf("the pending transactions got %d claims: the late work's turn starved them", claims)
	}
}

// The turn made due by hand, not waited for: a due late turn goes before a pending transaction, and one with nothing
// late gives way to it.
func TestADueLateTurnGoesFirstAndAnEmptyOneGivesWay(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "due-late-turn")
	if err != nil {
		t.Fatal(err)
	}
	drainLateWork(t, processor, f)
	seedPendingStream(t, f.db, f.blockchainID, f.transactionID, 1)
	mustExec(t, f.db, `DELETE FROM late_work_transactions`)
	linkTransactionToLedger(t, f)
	dueTurn := func() {
		t.Helper()
		asked := time.Now()
		processor.lateTurn = map[uuid.UUID]time.Time{f.blockchainID: asked.Add(-time.Minute)}
		if err := processor.ProcessNext(t.Context(), f.blockchainID, lateLinkStream); err != nil {
			t.Fatalf("a run whose late turn is due: %v, want it to find the late credit, then the pending transaction", err)
		}
		if processor.lateTurnDue(f.blockchainID, asked) {
			t.Fatal("the late work had its turn and stays due: nothing pending would confirm beside it")
		}
	}
	dueTurn()
	if !effectPosted(t, f.db, f.ownedEffectID) {
		t.Fatal("a late credit waits behind a pending transaction though its turn is due")
	}
	dueTurn()
	var counted bool
	if err := f.db.Raw(`SELECT processed_position IS NOT NULL FROM chain_transactions WHERE state <> 'confirmed'`).
		Row().Scan(&counted); err != nil || !counted {
		t.Fatalf("a due late turn with nothing late left the pending transaction unclaimed (%v)", err)
	}
}

// The same for the treasury gate: its catch-up waits for no idle run.
func TestTheTreasuryGateOpensWhilePendingTransactionsKeepTheLaneBusy(t *testing.T) {
	testutil.Budget(t)
	f := seedTreasuryNetwork(t, tronTreasury)
	credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-25"},
		{address: f.network.treasury, amount: "25"},
	}})
	template, _ := f.record(t, treasuryTransaction{position: 900, pending: true, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "1"},
	}})
	f.drain(t)
	seedPendingStream(t, f.db, f.blockchainID, template, 3000)
	claims, opened := busyLane(t, f.db, f.processor, f.blockchainID, f.stream,
		func() { f.completeHistory(t, 1, f.assetID) },
		func() bool { _, opened := f.gate(t, f.assetID); return opened }, 15*time.Second)
	if !opened {
		t.Fatalf("the treasury gate did not open in 15 s behind 3,000 pending transactions (%d claims)", claims)
	}
	if got := f.posted(t, credit); len(got) != 1 {
		t.Fatalf("the backlog's credit posted %q, want once", got)
	}
}

// The turn walks about half a second of the queue, then the pending claims go: walked whole, a queue holding every
// pending transaction (each new one is queued) kept the claims behind it, 227 a second against 470 at 1,000,000.
func TestALateTurnWalksAboutHalfASecondOfItsQueue(t *testing.T) {
	testutil.Budget(t)
	f := seedConfirmedTransactionWithoutVisibility(t)
	runtime := runtimeConnection(t, f.db)
	processor, err := NewProcessor(runtime, "bounded-late-turn")
	if err != nil {
		t.Fatal(err)
	}
	drainLateWork(t, processor, f)
	seedPendingStream(t, f.db, f.blockchainID, f.transactionID, 20000)
	mustExec(t, f.db, `
		INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id, queued_at)
		SELECT id, blockchain_id, now() - interval '1 hour' + row_number() OVER (ORDER BY id) * interval '1 microsecond'
		  FROM chain_transactions WHERE blockchain_id = ? AND state = 'detected'
		ON CONFLICT DO NOTHING`, f.blockchainID)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET node_heads_observed_at = clock_timestamp(),
		updated_at = clock_timestamp() WHERE blockchain_id = ? AND stream = ?`, f.blockchainID, lateLinkStream)
	// Each statement on the queue waits 100 ms, as on a database far away: its ten windows take seconds whole.
	var queueStatements atomic.Int64
	slowQueue := func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "late_work_transactions") {
			queueStatements.Add(1)
			time.Sleep(100 * time.Millisecond)
		}
	}
	callbacks := runtime.Callback()
	for _, err := range []error{
		callbacks.Row().Before("gorm:row").Register("test:slow_queue", slowQueue),
		callbacks.Raw().Before("gorm:raw").Register("test:slow_queue", slowQueue),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	processor.mu.Lock()
	processor.lateTurn[f.blockchainID] = time.Now().Add(-time.Minute)
	processor.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := processor.ProcessNext(ctx, f.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("a run with its late turn due behind 20,000 pending: %v; want a pending transaction claimed", err)
	}
	// Four statements a window: about half a second reads one or two of its ten, a slower database fewer.
	if read := queueStatements.Load(); read < 1 || read > 12 {
		t.Fatalf("the late turn sent %d statements to its queue of 20,000 before the pending claim, want at most "+
			"three windows' (4 a window)", read)
	}
}
