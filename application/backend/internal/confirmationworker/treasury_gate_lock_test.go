package confirmationworker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"gorm.io/gorm"
)

// A treasury network whose gate is due: a credit posted nowhere yet, and the treasury's walk complete.
func dueGate(t *testing.T) *treasuryFixture {
	t.Helper()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.foreign, amount: "-25"},
		{address: f.network.treasury, amount: "25"},
	}})
	f.drain(t)
	f.completeHistory(t, 1, f.assetID)
	return f
}

// Holders that take the count key shared, as another replica's posting writes do, one always holding it.
func steadySharedHolders(t *testing.T, db *gorm.DB, f *treasuryFixture) func() {
	t.Helper()
	stop := make(chan struct{})
	var holders sync.WaitGroup
	for offset := range 2 {
		holders.Go(func() {
			time.Sleep(time.Duration(offset) * 50 * time.Millisecond)
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = db.Transaction(func(tx *gorm.DB) error {
					if err := treasurycustody.LockShared(tx, f.blockchainID); err != nil {
						return err
					}
					time.Sleep(100 * time.Millisecond)
					return nil
				})
			}
		})
	}
	time.Sleep(100 * time.Millisecond)
	return func() { close(stop); holders.Wait() }
}

// R30-SCALE-GATE-COUNT-LOCK: a due gate behind a held count key leaves its turn at once instead of waiting in the
// lane's run, and every gateTries+1st turn waits for the key, so steady shared holders cannot keep it closed.
func TestADueGateOpensWithinItsTurnsWhileSharedHoldersKeepTheKey(t *testing.T) {
	t.Parallel()
	f := dueGate(t)
	release := steadySharedHolders(t, f.db, f)
	defer release()
	// The lane's run bounds every turn, so a turn that waits the holders out fails here instead of hanging.
	run, cancel := context.WithTimeout(t.Context(), runtimeconfig.DefaultConfirmationTimeout)
	defer cancel()
	opened := 0
	for turn := 1; turn <= 3*(gateTries+1) && opened == 0; turn++ {
		done, err := f.processor.openTreasuryGate(run, f.blockchainID)
		if err != nil {
			t.Fatalf("turn %d of a due gate behind shared holders: %v", turn, err)
		}
		if done {
			opened = turn
		}
	}
	if opened == 0 || opened > gateTries+1 {
		t.Fatalf("the gate opened at turn %d behind steady shared holders, want by turn %d", opened, gateTries+1)
	}
	if _, open := f.gate(t, f.assetID); !open {
		t.Fatal("the gate reported open, but no gate row holds it")
	}
}

// A Count holding the key exclusively: every turn leaves the gate closed with no error, the waiting one included,
// and the gate opens on the first turn once the Count ends.
func TestADueGateBehindACountLeavesItsTurnsWithoutAnError(t *testing.T) {
	t.Parallel()
	f := dueGate(t)
	counted, ended := make(chan struct{}), make(chan struct{})
	var count sync.WaitGroup
	count.Go(func() {
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			if err := treasurycustody.LockExclusive(tx, f.blockchainID); err != nil {
				return err
			}
			close(counted)
			<-ended
			return nil
		})
	})
	<-counted
	// Each turn in a run of the lane's length: one that waits for the Count to end fails with the run.
	for turn := 1; turn <= 2*(gateTries+1); turn++ {
		run, cancel := context.WithTimeout(t.Context(), runtimeconfig.DefaultConfirmationTimeout)
		done, err := f.processor.openTreasuryGate(run, f.blockchainID)
		cancel()
		if err != nil || done {
			close(ended)
			count.Wait()
			t.Fatalf("turn %d behind a Count: opened %t, %v; want it left closed without an error", turn, done, err)
		}
	}
	close(ended)
	count.Wait()
	if done, err := f.processor.openTreasuryGate(t.Context(), f.blockchainID); err != nil || !done {
		t.Fatalf("the first turn after the Count: opened %t, %v", done, err)
	}
}

// The round-30 measure (check-scale, TestZZR30SGateBehindAHeldCountLock): the lane under a pending stream with a gate
// due behind a held count key. Exclusively held, as a Count holds it, the gate took the key in the run's 4 s and the
// lane fell from 456 claims a second to 60; it keeps at least half its rate now, held either way.
func TestADueGateBehindAHeldCountKeyKeepsHalfTheClaimRate(t *testing.T) {
	testutil.Budget(t)
	for _, shared := range []bool{false, true} {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "-25"},
			{address: f.network.treasury, amount: "25"},
		}})
		template, _ := f.record(t, treasuryTransaction{position: 900, pending: true, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "1"},
		}})
		f.drain(t)
		seedPendingStream(t, f.db, f.blockchainID, template, 3000)
		rate := func(window time.Duration) float64 {
			claims, began := 0, time.Now()
			for time.Since(began) < window {
				ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultConfirmationTimeout)
				result, err := Drain(ctx, f.processor, f.blockchainID, f.stream,
					runtimeconfig.DefaultConfirmationDrainMaxTransactions)
				cancel()
				if err != nil {
					t.Fatalf("a run of the lane: %+v, %v", result, err)
				}
				claims += result.Processed
				// The scanner's heads, read every run as on BSC, make every pending transaction claimable again.
				mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET node_heads_observed_at = CURRENT_TIMESTAMP
					WHERE blockchain_id = ? AND stream = ?`, f.blockchainID, f.stream)
			}
			return float64(claims) / time.Since(began).Seconds()
		}
		before := rate(6 * time.Second)
		f.completeHistory(t, 1, f.assetID)
		held, release := make(chan struct{}), make(chan struct{})
		var holder sync.WaitGroup
		holder.Go(func() {
			_ = f.db.Transaction(func(tx *gorm.DB) error {
				lock := treasurycustody.LockExclusive
				if shared {
					lock = treasurycustody.LockShared
				}
				if err := lock(tx, f.blockchainID); err != nil {
					return err
				}
				close(held)
				<-release
				return nil
			})
		})
		<-held
		during := rate(10 * time.Second)
		_, openedWhileHeld := f.gate(t, f.assetID)
		close(release)
		holder.Wait()
		rate(3 * time.Second)
		_, opened := f.gate(t, f.assetID)
		t.Logf("held shared %t: %.0f claims a second with no gate due, %.0f with the gate due behind the key; "+
			"opened while held %t, after %t", shared, before, during, openedWhileHeld, opened)
		if during < before/2 || openedWhileHeld || !opened {
			t.Fatalf("held shared %t: %.0f claims a second behind the key against %.0f, opened while held %t, after %t",
				shared, during, before, openedWhileHeld, opened)
		}
	}
}
