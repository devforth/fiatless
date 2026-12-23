package depositrecon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The runtime role's pool, as the binary has: a statement cut at its deadline may close its connection.
func runtimePool(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if pool, err := runtime.DB(); err == nil {
		t.Cleanup(func() { pool.Close() })
	}
	return runtime
}

// A pass cut by its cycle resumes where it stopped: 20,000 earlier payments to one address, raised in cycles far
// shorter than one walk, end counted in full; each chunk reads its payments by key, never the address's history.
func TestARaisePassCutByItsCycleResumesWhereItStopped(t *testing.T) {
	const earlier = 20_000
	cycle := time.Millisecond // no host reads a chunk in it, so the growth below always runs
	f := seed(t)
	f.dustHistory(t, earlier)
	pair := Pair{DepositWalletID: f.deposit, ChainAssetID: f.native}
	runtime, walk := runtimePool(t, f.db), &raiseWalk{}
	resumed, stuck, last := 0, 0, ""
	for cycles := 1; ; cycles++ {
		ctx, cancel := context.WithTimeout(context.Background(), cycle)
		err := raiseArrivals(ctx, runtime, f.network, walk)
		cancel()
		// A cycle this host is too slow to read one chunk in doubles, up to the half a live pass raises in.
		if errors.Is(err, errRaiseCut) {
			cycle = min(2*cycle, interval/2)
		}
		// Either cut a cycle this short names: under -race a new connection alone can outlast its quarter.
		if err != nil && !strings.Contains(err.Error(), errRaiseCut.Error()) &&
			!strings.Contains(err.Error(), "an incident counted in full did not finish inside half the pass") {
			t.Fatalf("cycle %d: %v", cycles, err)
		}
		if walk.after == "" && err == nil {
			t.Logf("%d earlier arrivals raised in %d cycles of %s, %d of them resumed", earlier, cycles, cycle, resumed)
			break
		}
		if walk.after != "" {
			resumed++
		}
		// However slow the host (-race walks a few dozen payments a cycle), the walk must keep moving.
		if stuck++; walk.after != last {
			stuck, last = 0, walk.after
		}
		if stuck == 50 {
			t.Fatalf("%d cycles of %s left the walk after %q, unmoved for the last 50", cycles, cycle, walk.after)
		}
	}
	if resumed == 0 {
		t.Fatalf("premise: one cycle of %s walked all %d payments", cycle, earlier)
	}
	f.requireFollowed(t, "after the walk", []Pair{pair}, "0.00000000000002")

	var chunk []uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? ORDER BY tx_hash LIMIT ?`,
		f.network, raiseWalkChunk).Scan(&chunk).Error; err != nil {
		t.Fatal(err)
	}
	var effects, events int64
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			effectsBefore, eventsBefore := transactionReads(t, tx)
			if _, err := driftedShares(tx, chunk, func(paymentShare) bool { return true }); err != nil {
				return err
			}
			effects, events = transactionReads(t, tx)
			effects, events = effects-effectsBefore, events-eventsBefore
			return nil
		}); err != nil {
			t.Fatalf("read a chunk's drifted shares: %v", err)
		}
	})
	// Each payment's two effects and one event, read again by the own-spend test, each with its index entry.
	if effects > 10*raiseWalkChunk || events > 8*raiseWalkChunk {
		t.Errorf("a chunk of %d payments read %d effects and %d events at %d earlier arrivals, want at most 10 and 8 a payment",
			raiseWalkChunk, effects, events, earlier)
	}
}

// A walk follows every drift a full count finds and nothing it does not: a missing incident, a payment a reorg took
// while no follow ran, a dismissal, a payment confirmed without a follow, shares lost whole or in part; never an own
// spend, a pending payment, an asset the address requested or one that is not active.
func TestAWalkFollowsEveryDriftAFullCountFinds(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	wallets := []uuid.UUID{f.deposit}
	addresses := []string{depositAddress}
	for index := 2; index <= 6; index++ {
		address := fmt.Sprintf("0x%040x", 0xab00+index)
		wallets, addresses = append(wallets, f.addDepositWallet(t, address, "completed")), append(addresses, address)
	}
	quarantined := f.addToken(t, "quarantined", false)
	native := func(index int) Pair { return Pair{DepositWalletID: wallets[index], ChainAssetID: f.native} }
	pairs := []Pair{native(0), native(1), native(2), native(3), native(4), native(5),
		{DepositWalletID: wallets[0], ChainAssetID: f.token}}
	raise := func(step string, want ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), interval/2)
		defer cancel()
		if err := RaiseArrivals(ctx, runtimePool(t, f.db), f.network); err != nil {
			t.Fatalf("the raise pass %s: %v", step, err)
		}
		f.requireFollowed(t, step, pairs, want...)
		var opened int64
		if err := f.db.Raw(`SELECT count(*) FROM unrequested_arrival_incidents WHERE chain_asset_id = ?`,
			quarantined).Row().Scan(&opened); err != nil || opened != 0 {
			t.Fatalf("%s: %d incidents of the quarantined token (%v), want none", step, opened, err)
		}
	}

	f.payment(t, 1, strangerAddress, true, leg{f.native, strangerAddress, "-1.5"}, leg{f.native, addresses[0], "1.5"})
	f.payment(t, 2, treasuryAddress, true, leg{f.native, treasuryAddress, "-0.01"}, leg{f.native, addresses[0], "0.01"})
	f.payment(t, 3, strangerAddress, true, leg{f.token, addresses[0], "9"})
	_, dismissed := f.payment(t, 4, strangerAddress, true, leg{f.native, addresses[1], "2"})
	f.payment(t, 5, strangerAddress, true, leg{f.native, addresses[1], "3"})
	taken, _ := f.payment(t, 6, strangerAddress, true, leg{f.native, addresses[2], "4"},
		leg{f.native, addresses[2], "0.25"})
	f.payment(t, 7, strangerAddress, true, leg{f.native, addresses[2], "1"})
	f.payment(t, 8, strangerAddress, false, leg{f.native, addresses[3], "5"})
	f.payment(t, 9, strangerAddress, true, leg{f.native, addresses[4], "6"}, leg{quarantined, addresses[4], "60"})
	f.payment(t, 10, strangerAddress, true, leg{f.native, addresses[5], "2"})
	lost, _ := f.payment(t, 11, strangerAddress, true, leg{f.native, addresses[5], "3"})
	raise("after the first walk", "1.5", "5", "5.25", "0", "6", "5", "0")

	testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, taken)
	var incident uuid.UUID
	if err := f.db.Raw(`SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ? AND status = 'open'`,
		wallets[1]).Row().Scan(&incident); err != nil {
		t.Fatalf("premise: the second wallet's open incident: %v", err)
	}
	testutil.MustExec(t, f.db, `INSERT INTO unrequested_arrival_dismissals (chain_effect_id, incident_id) VALUES (?, ?)`,
		dismissed[0], incident)
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now()
		 WHERE blockchain_id = ? AND state = 'detected'`, f.network)
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET status = 'canonical', finality = 'confirmed'
		 WHERE blockchain_id = ? AND status = 'observed'`, f.network)
	testutil.MustExec(t, f.db, `
		DELETE FROM unrequested_arrival_payments AS share USING unrequested_arrival_incidents AS incident
		 WHERE share.incident_id = incident.id AND incident.status = 'open'
		   AND (incident.deposit_wallet_id = ? OR share.chain_transaction_id = ?)`, wallets[0], lost)
	raise("after changes no follow saw", "1.5", "3", "1", "5", "6", "5", "0")
}

// A cycle cut inside a chunk (here its wallet's lock is held elsewhere) reads it again next cycle, from where the walk
// stood, in half the size: a chunk too big for every cycle would otherwise never be read.
func TestAChunkItsCycleCutIsReadAgainInHalfTheSize(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	f.payment(t, 3, strangerAddress, true, leg{f.native, depositAddress, "2"})
	holder := f.db.Begin()
	defer holder.Rollback()
	if err := holder.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:unrequested_arrival:' || ?::text, 0))`,
		f.deposit).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	walk := &raiseWalk{}
	if err := raiseArrivals(ctx, runtimePool(t, f.db), f.network, walk); !errors.Is(err, errRaiseCut) ||
		walk.size != raiseWalkChunk/2 || walk.after != "" {
		t.Fatalf("a cut chunk = %v, walk after %q in chunks of %d; want the cut named, the walk where it stood and "+
			"chunks of %d", err, walk.after, walk.size, raiseWalkChunk/2)
	}
}

// An incident whose full count cannot finish (here its wallet's lock is held elsewhere) fails the pass by name in its
// half, and the walk still raises every other wallet's arrivals.
func TestAnIncidentItsFullCountCannotFinishHoldsBackNoOther(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	address := "0x" + strings.Repeat("ab", 20)
	other := f.addDepositWallet(t, address, "completed")
	f.payment(t, 3, strangerAddress, true, leg{f.native, depositAddress, "2"})
	f.payment(t, 4, strangerAddress, true, leg{f.native, depositAddress, "3"})
	f.follow(t, []Pair{{DepositWalletID: f.deposit, ChainAssetID: f.native}})
	testutil.MustExec(t, f.db, `
		DELETE FROM unrequested_arrival_payments AS share USING unrequested_arrival_incidents AS incident
		 WHERE share.incident_id = incident.id AND incident.deposit_wallet_id = ?`, f.deposit)
	f.payment(t, 5, strangerAddress, true, leg{f.native, address, "7"})
	holder := f.db.Begin()
	defer holder.Rollback()
	if err := holder.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:unrequested_arrival:' || ?::text, 0))`,
		f.deposit).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	err := RaiseArrivals(ctx, runtimePool(t, f.db), f.network)
	const cut = "an incident counted in full did not finish inside half the pass"
	if err == nil || !strings.Contains(err.Error(), cut) {
		t.Fatalf("a pass whose full count was held: %v, want the count's cut named", err)
	}
	runbook, readErr := os.ReadFile("../../../frontend/docs-site/operate/alerts/deposits.md")
	if readErr != nil || !strings.Contains(strings.Join(strings.Fields(string(runbook)), " "), cut) {
		t.Fatalf("the runbook's %s section does not explain a cut count (%v)", raiseCutDoc, readErr)
	}
	incidents, view := f.arrivalTotals(t, []Pair{{DepositWalletID: other, ChainAssetID: f.native}})
	if incidents[0] != "7" || view[0] != "7" {
		t.Fatalf("the other wallet's incident %v and view %v, want 7 raised beside the held one", incidents, view)
	}
}
