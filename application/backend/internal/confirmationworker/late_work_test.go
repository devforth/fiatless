package confirmationworker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every change that can give a confirmed transaction late work queues it in the writing transaction (migration 120):
// the late claims read only the queue, so a change that queued nothing would leave its money unposted for good. Each
// case reads the transaction once with nothing late (and drops it), then makes the one change.
func TestEachChangeThatGivesAConfirmedTransactionLateWorkQueuesIt(t *testing.T) {
	t.Parallel()
	for _, change := range []struct {
		name string
		// Before the first pass: an effect, at an address, nothing yet makes late work of.
		before func(t *testing.T, f lateLinkFixture) (uuid.UUID, string)
		// The one later change that makes it late work.
		after func(t *testing.T, f lateLinkFixture, effect uuid.UUID)
	}{
		{
			name: "an EVM-family sweep link",
			before: func(t *testing.T, f lateLinkFixture) (uuid.UUID, string) {
				linkTransactionToProject(t, f)
				return f.sweepTreasuryCredit(t), f.treasuryAddress
			},
			after: func(t *testing.T, f lateLinkFixture, _ uuid.UUID) {
				// The writers' guards need a whole sweep; this asks only whether the link's insert queues.
				mustExec(t, f.db, `ALTER TABLE evm_sweep_transaction_links
					DROP CONSTRAINT fk_evm_sweep_transaction_links_execution,
					DROP CONSTRAINT fk_evm_sweep_transaction_links_intent,
					DISABLE TRIGGER evm_sweep_transaction_links_insert_guard`)
				mustExec(t, f.db, `
					INSERT INTO evm_sweep_transaction_links (id, evm_sweep_leg_execution_id,
						signed_transaction_intent_id, chain_transaction_id, blockchain_id, tx_hash, source_address,
						destination_address, linked_by, linked_at, created_at)
					SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), id, blockchain_id, tx_hash, ?, ?,
					       'late-work-test', now(), now()
					  FROM chain_transactions WHERE id = ?`, f.depositAddress, f.treasuryAddress, f.transactionID)
			},
		},
		{
			name: "a Bitcoin sweep's treasury link",
			before: func(t *testing.T, f lateLinkFixture) (uuid.UUID, string) {
				linkTransactionToProject(t, f)
				return f.sweepTreasuryCredit(t), f.treasuryAddress
			},
			after: func(t *testing.T, f lateLinkFixture, _ uuid.UUID) {
				mustExec(t, f.db, `ALTER TABLE bitcoin_sweep_transaction_links
					DROP CONSTRAINT bitcoin_sweep_transaction_links_run_id_fkey,
					DROP CONSTRAINT bitcoin_sweep_transaction_links_sweep_intent_id_fkey`)
				mustExec(t, f.db, `
					INSERT INTO bitcoin_sweep_transaction_links (id, run_id, sweep_intent_id, chain_transaction_id,
						blockchain_id, tx_hash, address, is_treasury, linked_by, linked_at, created_at)
					SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), id, blockchain_id, tx_hash, ?, true,
					       'late-work-test', now(), now()
					  FROM chain_transactions WHERE id = ?`, f.treasuryAddress, f.transactionID)
			},
		},
		{
			name: "a naming of the customer's effect",
			before: func(t *testing.T, f lateLinkFixture) (uuid.UUID, string) {
				linkTransactionToProject(t, f)
				mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = NULL WHERE id = ?`, f.ownedEffectID)
				return f.ownedEffectID, f.depositAddress
			},
			after: func(t *testing.T, f lateLinkFixture, effect uuid.UUID) {
				// As the arrival door and the writer's re-observation name an effect.
				mustExec(t, f.db, `
					UPDATE chain_effects SET wallet_id = deposit.wallet_id
					  FROM deposit_wallets AS deposit
					 WHERE chain_effects.id = ? AND deposit.blockchain_id = chain_effects.blockchain_id`,
					effect)
			},
		},
		{
			name: "a late observed event at the inclusion block",
			before: func(t *testing.T, f lateLinkFixture) (uuid.UUID, string) {
				linkTransactionToProject(t, f)
				return uuid.New(), f.depositAddress
			},
			after: func(t *testing.T, f lateLinkFixture, effect uuid.UUID) {
				// As the history lane writes a token admitted after the transaction confirmed.
				event := uuid.New()
				mustExec(t, f.db, `
					INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash,
						chain_transaction_id, event_key, tx_id, event_kind, source, status, finality,
						allowlist_revision, event_time)
					SELECT ?, blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash, id,
					       'late-work:admitted:' || tx_hash, tx_hash, 'tron_trc20_transfer', 'indexer', 'observed',
					       'provisional', 1, now()
					  FROM chain_transactions WHERE id = ?`, event, f.transactionID)
				mustExec(t, f.db, `
					INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
						wallet_id, address, amount, raw_amount, kind)
					SELECT ?, deposit.blockchain_id, ?, 'deposit:admitted', 0, ?, deposit.wallet_id, deposit.address,
					       2.5::numeric, '2500000', 'balance_delta'
					  FROM deposit_wallets AS deposit WHERE deposit.blockchain_id = ?`,
					effect, event, f.assetID, f.blockchainID)
			},
		},
		{
			name: "an observed event re-anchored at the inclusion block",
			before: func(t *testing.T, f lateLinkFixture) (uuid.UUID, string) {
				linkTransactionToProject(t, f)
				return f.staleObservation(t), f.depositAddress
			},
			after: func(t *testing.T, f lateLinkFixture, effect uuid.UUID) {
				mustExec(t, f.db, `
					UPDATE chain_events AS event SET block_position = late.inclusion_position,
					       block_hash = late.inclusion_block_hash, updated_at = now()
					  FROM chain_transactions AS late, chain_effects AS effect
					 WHERE effect.id = ? AND event.id = effect.event_id AND late.id = event.chain_transaction_id`,
					effect)
			},
		},
	} {
		t.Run(change.name, func(t *testing.T) {
			f := seedConfirmedTransactionWithoutVisibility(t)
			processor, err := NewProcessor(f.db, "late-work-test")
			if err != nil {
				t.Fatal(err)
			}
			effect, address := change.before(t, f)
			drainLateWork(t, processor, f)
			if posted := effectPosted(t, f.db, effect); posted {
				t.Fatal("the effect posted before the change that owns it")
			}
			if queued := lateWorkQueued(t, f.db, f.transactionID); queued {
				t.Fatal("the transaction stayed queued with nothing late: the change below would prove nothing")
			}

			change.after(t, f, effect)
			drainLateWork(t, processor, f)
			if !effectPosted(t, f.db, effect) {
				t.Fatalf("the effect at %s never posted after the change: nothing queued its transaction", address)
			}
		})
	}
}

// Migration 120 queues what may hold late work on the day it applies, or that work would never be read: a confirmed
// transaction with an owned effect nobody posted is queued; one whose own effects are all posted is not.
func TestTheMigrationQueuesTheLateWorkItFinds(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "120_the_idle_tail_reads_only_what_changed.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	_, backfill, found := strings.Cut(string(raw), "-- Every transaction that may hold late work now")
	backfill, _, cut := strings.Cut(backfill, "\nGRANT ")
	if !found || !cut || !strings.Contains(backfill, "INSERT INTO public.late_work_transactions") {
		t.Fatalf("migration 120's backfill not found:\n%s", backfill)
	}
	backfill = backfill[strings.Index(backfill, "INSERT INTO"):]

	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-backfill")
	if err != nil {
		t.Fatal(err)
	}
	linkTransactionToProject(t, f)
	// The day the migration applies: late work, and no queue yet.
	mustExec(t, f.db, `DELETE FROM late_work_transactions`)
	mustExec(t, f.db, backfill)
	if !lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatal("the backfill did not queue a confirmed transaction with an owned effect nobody posted")
	}
	drainLateWork(t, processor, f)
	if !effectPosted(t, f.db, f.ownedEffectID) {
		t.Fatal("the backfilled transaction's owned effect never posted")
	}
	// Still confirming: the custody evaluation reads its movements from the queue.
	pending := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, processed_position, scanner_lag, created_at, updated_at)
		SELECT ?, blockchain_id, '0x' || repeat('4f', 32), inclusion_block_id, inclusion_position, inclusion_block_hash,
		       'detected', true, effective_policy_id, effective_policy_version, confirmation_mode,
		       required_confirmation_count, 0, required_confirmation_count, 0, now(), false, NULL, 0, now(), now()
		  FROM chain_transactions WHERE id = ?`, pending, f.transactionID)
	mustExec(t, f.db, `DELETE FROM late_work_transactions`)
	mustExec(t, f.db, backfill)
	if lateWorkQueued(t, f.db, f.transactionID) || !lateWorkQueued(t, f.db, pending) {
		t.Fatalf("the backfill queued the posted transaction %t and the confirming one %t; want only the second",
			lateWorkQueued(t, f.db, f.transactionID), lateWorkQueued(t, f.db, pending))
	}
}

// A sweep's treasury leg the linking lane missed while it confirmed: unnamed at the treasury, owned only by a link.
func (f lateLinkFixture) sweepTreasuryCredit(t *testing.T) uuid.UUID {
	t.Helper()
	effect := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind)
		SELECT ?, effect.blockchain_id, effect.event_id, 'treasury:' || ?, 2, effect.chain_asset_id, NULL, ?,
		       7.25::numeric, '7250000', 'balance_delta'
		  FROM chain_effects AS effect WHERE effect.id = ?`, effect, f.treasuryAddress, f.treasuryAddress,
		f.ownedEffectID)
	return effect
}

// A history observation of the transaction at another block, paying the customer: not at its inclusion, so stale.
func (f lateLinkFixture) staleObservation(t *testing.T) uuid.UUID {
	t.Helper()
	event, effect := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT ?, blockchain_id, NULL, 7, 'stale-block', id, 'late-work:' || tx_hash, tx_hash, 'tron_transfer',
		       'indexer', 'observed', 'provisional', 1, now()
		  FROM chain_transactions WHERE id = ?`, event, f.transactionID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind)
		SELECT ?, deposit.blockchain_id, ?, 'deposit:late', 0, ?, deposit.wallet_id, deposit.address, 1.5::numeric,
		       '1500000', 'balance_delta'
		  FROM deposit_wallets AS deposit WHERE deposit.blockchain_id = ?`,
		effect, event, f.assetID, f.blockchainID)
	return effect
}

func drainLateWork(t *testing.T, processor *Processor, f lateLinkFixture) {
	t.Helper()
	if _, err := Drain(t.Context(), processor, f.blockchainID, lateLinkStream, 50); err != nil {
		t.Fatalf("drain: %v", err)
	}
}

func effectPosted(t *testing.T, db *gorm.DB, effect uuid.UUID) bool {
	t.Helper()
	var posted bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM project_asset_postings WHERE chain_effect_id = ?)`, effect).
		Row().Scan(&posted); err != nil {
		t.Fatal(err)
	}
	return posted
}

// Locks a chunk of size from the queue's start as lateWorkChunk does, returning lateWorkSQL's argument for it.
func lockedLateWork(t *testing.T, tx *gorm.DB, blockchainID uuid.UUID, size int) string {
	t.Helper()
	chunk, _, err := lockLateWork(tx, blockchainID, lateWorkPosition{}, nil, int64(size))
	if err != nil {
		t.Fatalf("lock a late work chunk: %v", err)
	}
	return skipArray(chunk)
}

func lateWorkQueued(t *testing.T, db *gorm.DB, transaction uuid.UUID) bool {
	t.Helper()
	var queued bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM late_work_transactions WHERE chain_transaction_id = ?)`,
		transaction).Row().Scan(&queued); err != nil {
		t.Fatal(err)
	}
	return queued
}

// The queue's own protocol: the idle tail drops a row only while it holds it, so a writer that queues the same
// transaction meanwhile waits, then queues it again. A writer that skipped a held row (ON CONFLICT DO NOTHING does)
// would lose its change. Every queueing: a naming's, the one events, visibility and links share, a gate's and the
// tracked-address pass's.
func TestAChangeQueuedWhileTheIdleTailDropsTheRowQueuesItAgain(t *testing.T) {
	statement := func(query string) func(*testing.T, lateLinkFixture) func() error {
		return func(_ *testing.T, f lateLinkFixture) func() error {
			return func() error { return f.db.Exec(query, f.ownedEffectID).Error }
		}
	}
	for _, writer := range []struct {
		name string
		// Sets the change up; the write it returns queues the transaction.
		write func(*testing.T, lateLinkFixture) func() error
	}{
		{"a naming", statement(`UPDATE chain_effects SET wallet_id = wallet_id WHERE id = ?`)},
		{"a visibility row", statement(`
			INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			SELECT id, blockchain_id, 'deposit' FROM chain_transactions
			 WHERE id = (SELECT event.chain_transaction_id FROM chain_effects effect
			               JOIN chain_events event ON event.id = effect.event_id WHERE effect.id = ?)`)},
		{"a gate", func(t *testing.T, f lateLinkFixture) func() error {
			f.sweepTreasuryCredit(t)
			return func() error {
				return f.db.Exec(`INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
					VALUES (?, ?, 1)`, f.blockchainID, f.assetID).Error
			}
		}},
		{"the tracked-address pass", func(t *testing.T, f lateLinkFixture) func() error {
			// A debit nobody posted at an address whose tracking changed.
			mustExec(t, f.db, `
				INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
					wallet_id, address, amount, raw_amount, kind)
				SELECT gen_random_uuid(), blockchain_id, event_id, 'tracked:debit', 3, ?, NULL, 'tracked-mover',
				       -0.000001, '-1', 'balance_delta'
				  FROM chain_effects WHERE id = ?`, f.assetID, f.ownedEffectID)
			mustExec(t, f.db, `INSERT INTO late_work_addresses (blockchain_id, chain_asset_id, address)
				VALUES (?, ?, 'tracked-mover')`, f.blockchainID, f.assetID)
			processor, err := NewProcessor(f.db, "late-work-tracked")
			if err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := processor.queueTrackedAddresses(context.Background(), f.blockchainID)
				return err
			}
		}},
	} {
		t.Run(writer.name, func(t *testing.T) {
			f := seedConfirmedTransactionWithoutVisibility(t)
			write := writer.write(t, f)
			if !lateWorkQueued(t, f.db, f.transactionID) {
				t.Fatal("the seeded transaction is not queued")
			}
			// As a chunk does: the row picked and held while its predicates are read, then dropped.
			picked, release := make(chan struct{}), make(chan struct{})
			tail := make(chan error, 1)
			go func() {
				tail <- f.db.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SELECT 1 FROM late_work_transactions WHERE chain_transaction_id = ?
						FOR UPDATE SKIP LOCKED`, f.transactionID).Error; err != nil {
						return err
					}
					close(picked)
					<-release
					return tx.Exec(`DELETE FROM late_work_transactions WHERE chain_transaction_id = ?`,
						f.transactionID).Error
				})
			}()
			<-picked
			written := make(chan error, 1)
			go func() { written <- write() }()
			select {
			case err := <-written:
				close(release)
				<-tail
				t.Fatalf("the writer did not wait for the row the idle tail holds: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			close(release)
			if err := <-tail; err != nil {
				t.Fatalf("the idle tail's drop: %v", err)
			}
			if err := <-written; err != nil {
				t.Fatalf("the writer: %v", err)
			}
			if !lateWorkQueued(t, f.db, f.transactionID) {
				t.Fatal("the writer's change left its transaction unqueued after the drop it waited for")
			}
		})
	}
}

// A Count in flight holds the count lock: the run leaves the queue as it is, caught up and failing nothing, and the
// next run reads it. Waiting there instead would cut an EVM run behind every Count.
func TestTheQueueWaitsOutACountWithoutWaitingOrFailing(t *testing.T) {
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-count")
	if err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	counting := make(chan error, 1)
	go func() {
		counting <- f.db.Transaction(func(tx *gorm.DB) error {
			if err := treasurycustody.LockExclusive(tx, f.blockchainID); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	started := time.Now()
	result, err := Drain(ctx, processor, f.blockchainID, lateLinkStream, 50)
	cancel()
	if err != nil || result.Disposition != DrainCaughtUp || time.Since(started) > time.Second ||
		!lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatalf("a run during a Count = %+v, %v in %s, queued %t; want caught up at once, the queue untouched",
			result, err, time.Since(started), lateWorkQueued(t, f.db, f.transactionID))
	}
	close(release)
	if err := <-counting; err != nil {
		t.Fatalf("the Count's transaction: %v", err)
	}
	drainLateWork(t, processor, f)
	if lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatal("the run after the Count left the transaction queued")
	}
}

// A chunk read past its cut is halved and read again, never failed: one too big for the lease would otherwise fail
// every run at the same size.
func TestALateWorkChunkPastItsCutIsHalvedAndNeverFails(t *testing.T) {
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-cut")
	if err != nil {
		t.Fatal(err)
	}
	processor.writeLease = time.Second
	processor.lateChunk.Store(4)
	// Every chunk read waits while another transaction holds the queue.
	held, release := make(chan struct{}), make(chan struct{})
	holding := make(chan error, 1)
	go func() {
		holding <- f.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`LOCK TABLE late_work_transactions IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	// Two cuts (4, then 2), then too little of the run is left to start a third chunk.
	ctx, cancel := context.WithTimeout(context.Background(), 2*lateWorkCut+lateWorkReserve/2)
	result, err := Drain(ctx, processor, f.blockchainID, lateLinkStream, 50)
	cancel()
	close(release)
	if err := <-holding; err != nil {
		t.Fatalf("the transaction holding the queue: %v", err)
	}
	if err != nil || result.Disposition != DrainCaughtUp || processor.lateChunk.Load() != 1 {
		t.Fatalf("a run whose chunk reads wait = %+v, %v with chunk %d; want caught up, the chunk halved to one",
			result, err, processor.lateChunk.Load())
	}
	drainLateWork(t, processor, f)
	if lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatal("the run after the queue's lock left the transaction queued")
	}
}

// A chunk is halved when it took over the target and doubled when a full one took under a quarter of it.
func TestALateWorkChunkFollowsItsDuration(t *testing.T) {
	t.Parallel()
	processor := &Processor{}
	for _, step := range []struct {
		size, want int64
		rows       int
		took       time.Duration
	}{
		{size: 64, rows: 64, took: 2 * lateWorkTarget, want: 32},
		{size: 1, rows: 1, took: 10 * lateWorkTarget, want: 1},
		{size: 64, rows: 64, took: lateWorkTarget / 8, want: 128},
		{size: 64, rows: 10, took: lateWorkTarget / 8, want: 64},
		{size: lateWorkMaximum, rows: lateWorkMaximum, took: time.Millisecond, want: lateWorkMaximum},
		{size: 64, rows: 64, took: lateWorkTarget / 2, want: 64},
	} {
		processor.lateChunk.Store(step.size)
		processor.adaptLateChunk(step.size, step.rows, step.took)
		if got := processor.lateChunk.Load(); got != step.want {
			t.Errorf("a chunk of %d that read %d rows in %s: next %d, want %d",
				step.size, step.rows, step.took, got, step.want)
		}
	}
}

// The custody evaluation left the money lane: an idle pass evaluates nothing, and the custody task's run reports a
// cut as its own failure, where the idle tail only logged it.
func TestTheCustodyEvaluationIsItsOwnTask(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.readTreasury(t, f.assetID, 50, "1")
	if err := f.processor.ProcessNext(t.Context(), f.blockchainID, f.stream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("idle pass = %v", err)
	}
	if got := f.evaluation(t, f.assetID); got.Evaluated {
		t.Fatalf("the money lane evaluated custody: %+v", got)
	}
	task := CustodyTask("canonical-tron-custody-evaluation-"+f.blockchainID.String(), f.processor, f.blockchainID)
	if !task.Optional || task.CycleDelay == nil || *task.CycleDelay != CustodyEvaluationInterval ||
		task.Timeout != CustodyEvaluationInterval {
		t.Fatalf("custody task = %+v, want optional, every %s with that budget", task, CustodyEvaluationInterval)
	}
	cut, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	<-cut.Done()
	if err := task.Do(cut); err == nil || !errors.Is(err, context.DeadlineExceeded) &&
		!strings.Contains(err.Error(), "deadline") {
		t.Fatalf("a run its budget cut = %v, want the cut as the task's failure", err)
	}
	if err := task.Do(t.Context()); err != nil {
		t.Fatalf("custody task: %v", err)
	}
	if got := f.evaluation(t, f.assetID); !got.Evaluated {
		t.Fatalf("the custody task left the reading unevaluated: %+v", got)
	}
}
