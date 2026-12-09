package confirmationworker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Fork b shifts every log index by one, as a re-inclusion after another transaction does.
func shiftedOnForkB(observation chainevm.Observation, hash string, position uint64) chainevm.Observation {
	observation = stampEVM(observation, hash, position)
	if strings.Contains(hash, "b0b") {
		logs := slices.Clone(observation.Logs)
		for index := range logs {
			logs[index].LogIndex++
		}
		observation.Logs = logs
	}
	return observation
}

// Each shifted key meets an orphaned event of another transfer: 450 are superseded in as many statements as 20.
func TestAMultiSendReincludedAtShiftedLogIndexesIsWrittenInStatementsThatDoNotGrowWithIt(t *testing.T) {
	t.Parallel()
	var counts []int
	for _, n := range []int{20, 450} {
		f := seedEVMCustomersOn(t, "97")
		// One transfer to customer A keeps the payment tracked; the rest pay outside addresses.
		recipients := []string{f.customerA}
		for index := 1; index < n; index++ {
			recipients = append(recipients, fmt.Sprintf("0x%040x", 0xabc000000+index))
		}
		dust := dustTo(f, recipients)
		node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
			payload: []chainevm.Observation{dust}, stamp: shiftedOnForkB, prefix: "0x",
			started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
		runtime, statements := testutil.CaptureSQL(runtimeConnection(t, f.db))
		scanner, _ := bscScannerOn(t, runtime, f, node)
		node.move("a", 15)
		if _, err := scan.Drain(context.Background(), scanner, 32); err != nil {
			t.Fatal(err)
		}
		node.move("b", 16)
		// The rewind, then fork b's empty block 12.
		for _, want := range []scan.Outcome{scan.OutcomeRewound, scan.OutcomeBlock} {
			if result, err := scanner.RunOnce(context.Background()); err != nil || result.Outcome != want {
				t.Fatalf("%d transfers, before the re-inclusion: %+v %v", n, result, err)
			}
		}
		before := len(*statements)
		if result, err := scanner.RunOnce(context.Background()); err != nil || result.Outcome != scan.OutcomeBlock {
			t.Fatalf("%d transfers re-included at shifted log indexes: %+v %v", n, result, err)
		}
		counts = append(counts, len(*statements)-before)
		var events struct{ Moved, Retired, Stayed int64 }
		if err := f.db.Raw(`
			SELECT count(*) FILTER (WHERE event.status = 'canonical' AND event.block_position = 13) AS moved,
			       count(*) FILTER (WHERE event.status = 'orphaned' AND event.event_key LIKE '%#superseded:%') AS retired,
			       count(*) FILTER (WHERE event.status = 'orphaned' AND event.event_key NOT LIKE '%#superseded:%')
			           AS stayed
			  FROM chain_events AS event JOIN chain_transactions AS payment ON payment.id = event.chain_transaction_id
			 WHERE payment.blockchain_id = ? AND payment.tx_hash = ?`, f.blockchainID, dust.TxHash).
			Scan(&events).Error; err != nil {
			t.Fatal(err)
		}
		// The fee event moves too; key 0 names no transfer at block 13 and keeps its own.
		if events.Moved != int64(n)+1 || events.Retired != int64(n)-1 || events.Stayed != 1 {
			t.Fatalf("%d transfers re-included at shifted log indexes: %+v, want %d at block 13, %d retired, 1 orphaned",
				n, events, n+1, n-1)
		}
	}
	if counts[0] != counts[1] {
		t.Errorf("re-including 20 transfers at shifted log indexes took %d statements, 450 took %d", counts[0], counts[1])
	}
}

// Requested, unrequested and customer A's repeated transfers re-included at shifted log indexes: written inside the
// BSC runs, then each requested transfer credited once; superseded keys keep their reversed credits, retired.
func TestAMultiSendReincludedAtShiftedLogIndexesPostsOnce(t *testing.T) {
	testutil.Budget(t)
	multiSendReincludedAtShiftedLogIndexes(t)
}

// The per-commit copy, at dustCount's 20 transfers to each kind of address.
func TestASmallMultiSendReincludedAtShiftedLogIndexesPostsOnce(t *testing.T) {
	t.Parallel()
	multiSendReincludedAtShiftedLogIndexes(t)
}

func multiSendReincludedAtShiftedLogIndexes(t *testing.T) {
	t.Helper()
	f := seedEVMCustomersOn(t, "97")
	n := dustCount(1000)
	requested := seedCustomers(t, f, "c1", n, f.native, f.token)
	unrequested := seedCustomers(t, f, "c2", n, f.native)
	// Production's autovacuum keeps statistics on the customers; the payment itself is fresh.
	mustExec(t, f.db, `ANALYZE`)
	dust := dustTo(f, slices.Concat(requested, unrequested, slices.Repeat([]string{f.customerA}, n)))
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
		payload: []chainevm.Observation{dust}, stamp: shiftedOnForkB, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 8, run, bscLeaseWait)
	mustExec(t, f.db, `ANALYZE chain_transactions, chain_events, chain_effects, chain_blocks`)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "shifted-reinclusion")
	if err != nil {
		t.Fatal(err)
	}
	credited := int64(2 * n)
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 4, func() bool {
		return postedFor(t, f.db, f.blockchainID, dust.TxHash).Roots == credited
	})
	node.move("b", 16)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 15, 8, run, bscLeaseWait)
	confirmWithin(t, evmConfirmation(processor, f.blockchainID), 4, func() bool {
		return postedFor(t, f.db, f.blockchainID, dust.TxHash).State == "confirmed"
	})
	for range 2 {
		if _, err := evmConfirmation(processor, f.blockchainID)(); err != nil {
			t.Fatalf("an idle confirmation run: %v", err)
		}
	}

	var got struct {
		Live, Stale, Twice, Retired int64
		Net                         int64
	}
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE live = 1 AND status = 'canonical') AS live,
		       count(*) FILTER (WHERE live = 1 AND status <> 'canonical') AS stale,
		       count(*) FILTER (WHERE live NOT IN (0, 1)) AS twice,
		       count(DISTINCT event_id) FILTER (WHERE retired) AS retired,
		       (SELECT (COALESCE(sum(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0) * 1e6)::bigint
		          FROM ledger_postings WHERE chain_asset_id = ?) AS net
		  FROM (SELECT event.id AS event_id, event.status, event.event_key LIKE '%#superseded:%' AS retired,
		               count(root.id) - count(reversal.id) + count(reapplied.id) AS live
		          FROM chain_transactions AS payment
		          JOIN chain_events AS event ON event.chain_transaction_id = payment.id
		          JOIN chain_effects AS effect ON effect.event_id = event.id
		          LEFT JOIN ledger_postings AS root ON root.chain_effect_id = effect.id
		          LEFT JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = root.id
		          LEFT JOIN ledger_postings AS reapplied ON reapplied.reverses_posting_id = reversal.id
		         WHERE payment.blockchain_id = ? AND payment.tx_hash = ?
		         GROUP BY event.id, event.status, event.event_key, effect.id) AS chains`,
		f.token, f.blockchainID, dust.TxHash).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	// Every requested and unrequested key now names the transfer before it; customer A's equal ones agree.
	if got.Live != credited || got.Stale != 0 || got.Twice != 0 || got.Retired != int64(2*n) || got.Net != credited {
		t.Fatalf("after the re-inclusion at shifted log indexes: %+v (payment %+v); want %d transfers credited once "+
			"at canonical events, netting %d units, and %d events retired", got,
			postedFor(t, f.db, f.blockchainID, dust.TxHash), credited, credited, 2*n)
	}
	raised := unitIncidents(t, f.db, f.blockchainID, f.token)
	if raised.Open != int64(n) || raised.Unit != int64(n) {
		t.Fatalf("incidents %+v, want %d open, each holding its 1 unit", raised, n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := depositrecon.RaiseArrivals(ctx, runtimeConnection(t, f.db), f.blockchainID); err != nil {
		t.Fatalf("the raise pass after the re-inclusion: %v", err)
	}
	if after := unitIncidents(t, f.db, f.blockchainID, f.token); after != raised {
		t.Fatalf("the raise pass moved the incidents from %+v to %+v", raised, after)
	}
}
