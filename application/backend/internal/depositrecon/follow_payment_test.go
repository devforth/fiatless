package depositrecon

import (
	"context"
	"encoding/json"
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

// The pairs a full count finds stale: an open incident missing (active assets only), counting something else, or
// recording shares that do not add up to it.
var staleArrivalsSQL = `
	WITH holder AS MATERIALIZED (
	    SELECT NULL::uuid AS incident_id, ` + ArrivalHolder + `
	     WHERE deposit.blockchain_id = ? AND deposit.status = 'active'
	), ` + ArrivalsAtHolders("") + `, undecided AS (
	    SELECT unsent.deposit_wallet_id, unsent.chain_asset_id, sum(unsent.amount) AS amount
	      FROM unsent
	     WHERE NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                        WHERE dismissal.chain_effect_id = unsent.chain_effect_id)
	     GROUP BY unsent.deposit_wallet_id, unsent.chain_asset_id
	), incumbent AS (
	    SELECT incident.deposit_wallet_id, incident.chain_asset_id, incident.amount,
	           (SELECT sum(counted.amount) FROM unrequested_arrival_payments AS counted
	             WHERE counted.incident_id = incident.id) AS shares
	      FROM unrequested_arrival_incidents AS incident
	     WHERE incident.blockchain_id = ? AND incident.status = 'open'
	)
	SELECT deposit_wallet_id, chain_asset_id
	  FROM undecided FULL JOIN incumbent USING (deposit_wallet_id, chain_asset_id)
	 WHERE CASE WHEN incumbent.amount IS NULL
	            THEN EXISTS (SELECT 1 FROM chain_assets AS asset
	                          WHERE asset.id = undecided.chain_asset_id AND asset.state = 'active')
	            ELSE undecided.amount IS DISTINCT FROM incumbent.amount
	                 OR incumbent.shares IS DISTINCT FROM incumbent.amount END
	 ORDER BY deposit_wallet_id, chain_asset_id`

// The worker's follow of one payment, as the runtime role runs it.
func (f *fixture) followPayment(t *testing.T, payment uuid.UUID, pairs ...Pair) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error { return FollowPayment(tx, payment, pairs...) }); err != nil {
			t.Fatalf("follow payment %s: %v", payment, err)
		}
	})
}

// Each pair's open incident holds what unrequested_arrivals counts there, its payments' shares add up to it, and the
// raise pass finds nothing stale.
func (f *fixture) requireFollowed(t *testing.T, step string, pairs []Pair, want ...string) {
	t.Helper()
	incidents, view := f.arrivalTotals(t, pairs)
	if strings.Join(incidents, " ") != strings.Join(want, " ") || strings.Join(view, " ") != strings.Join(want, " ") {
		t.Fatalf("%s: open incidents %v and unrequested_arrivals %v, want both %v", step, incidents, view, want)
	}
	var unbalanced []string
	if err := f.db.Raw(`
		SELECT incident.id::text || ' holds ' || trim_scale(incident.amount)::text || ', its shares ' ||
		       COALESCE(trim_scale(shares.amount)::text, 'none')
		  FROM unrequested_arrival_incidents AS incident
		 CROSS JOIN LATERAL (SELECT sum(share.amount) AS amount FROM unrequested_arrival_payments AS share
		                      WHERE share.incident_id = incident.id) AS shares
		 WHERE incident.blockchain_id = ? AND incident.status = 'open'
		   AND shares.amount IS DISTINCT FROM incident.amount`, f.network).Scan(&unbalanced).Error; err != nil {
		t.Fatal(err)
	}
	if len(unbalanced) > 0 {
		t.Fatalf("%s: %v", step, unbalanced)
	}
	var stale []Pair
	if err := f.db.Raw(staleArrivalsSQL, f.network, f.network).Scan(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("%s: the raise pass finds %+v stale", step, stale)
	}
}

// Each confirmation, reorg and late event follows only its own payment's share, and every step leaves each incident
// at what unrequested_arrivals counts.
func TestEachPaymentsOwnFollowKeepsItsIncidentAtWhatTheViewCounts(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	wallets := []uuid.UUID{f.deposit}
	addresses := []string{depositAddress}
	for index := 2; index <= 7; index++ {
		address := fmt.Sprintf("0x%040x", 0xab00+index)
		wallets, addresses = append(wallets, f.addDepositWallet(t, address, "completed")), append(addresses, address)
	}
	other := f.addToken(t, "active", false)
	native := func(index int) Pair { return Pair{DepositWalletID: wallets[index], ChainAssetID: f.native} }
	pairs := []Pair{native(0), native(1), native(2), native(3), native(4), native(5), native(6),
		{DepositWalletID: wallets[0], ChainAssetID: f.token}, {DepositWalletID: wallets[6], ChainAssetID: other}}

	first, _ := f.payment(t, 1, strangerAddress, true, leg{f.native, strangerAddress, "-1.5"}, leg{f.native, addresses[0], "1.5"})
	f.followPayment(t, first, native(0))
	own, _ := f.payment(t, 2, treasuryAddress, true, leg{f.native, treasuryAddress, "-0.01"}, leg{f.native, addresses[0], "0.01"})
	f.followPayment(t, own, native(0))
	token, _ := f.payment(t, 3, strangerAddress, true, leg{f.token, addresses[0], "9"})
	f.followPayment(t, token, pairs[7])
	second, _ := f.payment(t, 5, strangerAddress, true, leg{f.native, addresses[1], "3"})
	f.followPayment(t, second, native(1))
	ownLower, _ := f.payment(t, 6, strings.ToLower(treasuryAddress), true, leg{f.native, addresses[1], "0.5"})
	f.followPayment(t, ownLower, native(1))
	unsigned, _ := f.payment(t, 7, "", true, leg{f.native, treasuryAddress, "-4"}, leg{f.native, addresses[2], "4"})
	f.followPayment(t, unsigned, native(2))
	spent, _ := f.payment(t, 8, strangerAddress, true, leg{f.native, addresses[0], "-1"}, leg{f.native, addresses[3], "1"})
	f.followPayment(t, spent, native(0), native(3))
	pending, _ := f.payment(t, 9, strangerAddress, false, leg{f.native, addresses[4], "5"})
	f.followPayment(t, pending, native(4))
	orphaned, _ := f.payment(t, 10, strangerAddress, true, leg{f.native, addresses[5], "6"})
	testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, orphaned)
	f.followPayment(t, orphaned, native(5))
	both, _ := f.payment(t, 11, strangerAddress, true, leg{f.native, addresses[6], "7"}, leg{other, addresses[6], "70"})
	f.followPayment(t, both, native(6), pairs[8])
	f.requireFollowed(t, "after each payment's confirmation", pairs, "1.5", "3", "0", "0", "0", "0", "7", "0", "70")

	// A reorg takes the first payment's event back and a re-inclusion confirms it again.
	eventsOf := func(payment uuid.UUID, status string) {
		testutil.MustExec(t, f.db, `UPDATE chain_events SET status = ? WHERE chain_transaction_id = ?`, status, payment)
	}
	eventsOf(first, "orphaned")
	f.followPayment(t, first, native(0))
	f.requireFollowed(t, "after the reorg", pairs, "0", "3", "0", "0", "0", "0", "7", "0", "70")
	eventsOf(first, "canonical")
	f.followPayment(t, first, native(0))
	f.requireFollowed(t, "after the re-inclusion", pairs, "1.5", "3", "0", "0", "0", "0", "7", "0", "70")

	// A late event adds to a payment already counted, another payment joins it, and a repeated follow moves nothing.
	lateEvent := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time)
		SELECT ?, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key || ':late', tx_id,
		       event_kind, source, status, finality, allowlist_revision, event_time
		  FROM chain_events WHERE chain_transaction_id = ?`, lateEvent, second)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (gen_random_uuid(), ?, ?, 'late:0', 0, ?, ?, 2, '2', 'balance_delta')`,
		f.network, lateEvent, f.native, strings.ToLower(addresses[1]))
	f.followPayment(t, second, native(1))
	third, _ := f.payment(t, 12, strangerAddress, true, leg{f.native, addresses[1], "1"})
	f.followPayment(t, third, native(1))
	f.followPayment(t, third, native(1))
	f.requireFollowed(t, "after a late event and a second payment", pairs, "1.5", "6", "0", "0", "0", "0", "7", "0", "70")
	// A reorg of one of two payments keeps the incident open at the other's share.
	eventsOf(third, "orphaned")
	f.followPayment(t, third, native(1))
	f.requireFollowed(t, "after one of two payments left", pairs, "1.5", "5", "0", "0", "0", "0", "7", "0", "70")
}

// count earlier payments of 1 wei each from a stranger to depositAddress, on statistics taken before them.
func (f *fixture) dustHistory(t *testing.T, count int) {
	t.Helper()
	f.scanThrough(t, 20)
	testutil.MustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects",
		"unrequested_arrival_incidents", "unrequested_arrival_payments", "unrequested_arrival_dismissals"} {
		testutil.MustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	testutil.MustExec(t, f.db, `
		WITH paid AS (
		    INSERT INTO chain_transactions (
		        id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
		        effective_policy_id, effective_policy_version, required_confirmation_count,
		        current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
		        confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag, sender_address, created_at, updated_at)
		    SELECT gen_random_uuid(), ?, '0xdd' || lpad(to_hex(n), 62, '0'), block.id, block.position, block.block_hash,
		           'confirmed', true, ?, ?, 1, 1, 0, 100, block.position, now(), now(), false, 0, ?, now(), now()
		      FROM generate_series(1, ?) AS n
		      JOIN chain_blocks AS block ON block.blockchain_id = ? AND block.position = 5
		    RETURNING id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash),
		event AS (
		    INSERT INTO chain_events (
		        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
		        event_kind, source, status, finality, allowlist_revision, event_time)
		    SELECT gen_random_uuid(), ?, inclusion_block_id, inclusion_position, inclusion_block_hash, id,
		           'dust:' || tx_hash, tx_hash, 'recon_fixture_transfer', 'node', 'canonical', 'confirmed', 1, now()
		      FROM paid
		    RETURNING id)
		INSERT INTO chain_effects (
		    id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, event.id, 'dust:' || side.leg, side.leg, ?, lower(side.address), side.amount,
		       side.raw, 'balance_delta'
		  FROM event
		 CROSS JOIN (VALUES (0, ?::text, -0.000000000000000001, '-1'), (1, ?::text, 0.000000000000000001, '1'))
		       AS side (leg, address, amount, raw)`,
		f.network, f.policyID, f.policyVersion, strangerAddress, count, f.network, f.network, f.network, f.native,
		strangerAddress, depositAddress)
}

// Reads by this transaction so far: effects and events.
func transactionReads(t *testing.T, tx *gorm.DB) (int64, int64) {
	t.Helper()
	var effects, events int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)) FILTER (WHERE relname = 'chain_effects'), 0),
		       COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)) FILTER (WHERE relname = 'chain_events'), 0)
		  FROM pg_stat_xact_user_tables`).Row().Scan(&effects, &events); err != nil {
		t.Fatalf("count the transaction's reads: %v", err)
	}
	return effects, events
}

// From a connection's sixth follow on, the plan cache may give the follow its generic plan, made for arrays of any
// length, which took longer at each payment to the same ten thousand addresses. Even in a session that asks for the
// generic plan, PostgreSQL plans each follow for its own arrays.
func TestAFollowIsPlannedForItsOwnArraysWhereTheSessionWantsTheGenericPlan(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	pair := Pair{DepositWalletID: f.deposit, ChainAssetID: f.native}
	payment, _ := f.payment(t, 3, strangerAddress, true, leg{f.native, depositAddress, "0.5"})
	var generic, custom int64
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL plan_cache_mode = force_generic_plan`).Error; err != nil {
				return err
			}
			if err := FollowPayment(tx, payment, pair); err != nil {
				return err
			}
			// The connection's statement cache prepared the follow; PostgreSQL counts the plans it ran on.
			return tx.Raw(`SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE strpos(statement, ?) > 0`,
				"WITH share AS MATERIALIZED").Row().Scan(&generic, &custom)
		}); err != nil {
			t.Fatalf("follow the payment in a session that wants the generic plan: %v", err)
		}
	})
	if generic != 0 || custom != 1 {
		t.Errorf("the follow ran on %d generic and %d custom plans, want one plan made for its own arrays", generic, custom)
	}
	f.requireFollowed(t, "after the follow", []Pair{pair}, "0.5")
}

// Every node's "Rows Removed by Join Filter" in a JSON plan, summed.
func joinFilterRemoved(node map[string]any) float64 {
	removed, _ := node["Rows Removed by Join Filter"].(float64)
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		removed += joinFilterRemoved(child.(map[string]any))
	}
	return removed
}

// At 100,000 earlier arrivals to one address on stale statistics, the pass never pairs every arrival with every
// payment, the next payment's follow reads a handful of rows, and the door's count stays fast.
func TestAPaymentsFollowReadsItsOwnArrivalNotTheAddressHistory(t *testing.T) {
	testutil.Budget(t)
	requireFollowReadsItsOwnArrival(t, 100_000)
}

// The per-commit twin: the same reads and join bounds at 1,000 earlier arrivals.
func TestAPaymentsFollowReadsItsOwnArrivalAtAThousandEarlierOnes(t *testing.T) {
	requireFollowReadsItsOwnArrival(t, 1_000)
}

func requireFollowReadsItsOwnArrival(t *testing.T, earlier int) {
	t.Helper()
	arrivedWei := fmt.Sprintf("0.%018d", earlier+1)
	f := seed(t)
	f.dustHistory(t, earlier)
	pair := Pair{DepositWalletID: f.deposit, ChainAssetID: f.native}

	runtimeTransaction := func(work func(tx *gorm.DB) error) error {
		var err error
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Transaction(work)
		})
		return err
	}
	// The pass's statement as the pass runs it, rolled back: no join pairs the arrivals with the payments.
	rolledBack := errors.New("rolled back")
	var plan string
	if err := runtimeTransaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL statement_timeout = '60s'`).Error; err != nil {
			return err
		}
		if err := tx.Raw(`EXPLAIN (ANALYZE, FORMAT JSON) `+followArrivalsSQL,
			"{"+f.deposit.String()+"}", "{"+f.native.String()+"}").Row().Scan(&plan); err != nil {
			return err
		}
		return rolledBack
	}); !errors.Is(err, rolledBack) {
		t.Fatalf("explain the full count: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
		t.Fatal(err)
	}
	if removed := joinFilterRemoved(nodes[0]["Plan"].(map[string]any)); removed > float64(earlier) {
		t.Fatalf("the full count's joins filtered out %.0f rows for %d arrivals, pairing them with each other:\n%s",
			removed, earlier, plan)
	}
	started := time.Now()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ctx, cancel := context.WithTimeout(context.Background(), interval)
		defer cancel()
		if err := RaiseArrivals(ctx, runtime, f.network); err != nil {
			t.Fatalf("the raise pass, inside its %s cycle: %v", interval, err)
		}
	})
	raised := time.Since(started)

	next, _ := f.payment(t, 12, strangerAddress, true, leg{f.native, strangerAddress, "-0.000000000000000001"},
		leg{f.native, depositAddress, "0.000000000000000001"})
	var effects, events int64
	if err := runtimeTransaction(func(tx *gorm.DB) error {
		effectsBefore, eventsBefore := transactionReads(t, tx)
		if err := FollowPayment(tx, next, pair); err != nil {
			return err
		}
		effects, events = transactionReads(t, tx)
		effects, events = effects-effectsBefore, events-eventsBefore
		return nil
	}); err != nil {
		t.Fatalf("follow the next payment: %v", err)
	}
	t.Logf("%d earlier arrivals: the raise pass counted them in %s; the next payment's follow read %d effects and %d "+
		"events", earlier, raised.Round(time.Millisecond), effects, events)
	// The payment's own credits and its event, read once into the own-spend test.
	if effects > 20 || events > 20 {
		t.Errorf("the next payment's follow read %d effects and %d events at %d earlier arrivals, want at most 20 each",
			effects, events, earlier)
	}
	// The door's count, through unrequested_arrivals.
	counted := time.Now()
	var arrived string
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.db.WithContext(ctx).Raw(`
		SELECT trim_scale(counts.arrived)::text
		  FROM (SELECT ?::uuid AS deposit_wallet_id, ?::uuid AS chain_asset_id) AS incident
		 CROSS JOIN LATERAL (`+ArrivalCounts+`) AS counts`, f.deposit, f.native).Row().Scan(&arrived); err != nil ||
		arrived != arrivedWei {
		t.Fatalf("the door's count of the incident: %s after %s, %v; want %d wei inside 30 s", arrived,
			time.Since(counted).Round(time.Millisecond), err, earlier+1)
	}
	f.requireFollowed(t, "after the next payment", []Pair{pair}, arrivedWei)
}

// A raise pass that cannot finish (here a stale incident's wallet is locked elsewhere) ends at half the cycle, so the
// balance readings still run and are recorded, and the cycle names the pass's failure.
func TestASlowRaisePassLeavesTheReadingsHalfTheCycle(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	f.payment(t, 3, strangerAddress, true, leg{f.native, depositAddress, "0.5"})
	holder := f.db.Begin()
	defer holder.Rollback()
	if err := holder.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:unrequested_arrival:' || ?::text, 0))`,
		f.deposit).Error; err != nil {
		t.Fatal(err)
	}
	view := at(5, map[uuid.UUID]string{f.native: "0.5", f.token: "0"})
	// A pool, as the binary has: a statement cut at the pass's deadline may close its connection.
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if pool, err := runtime.DB(); err == nil {
		defer pool.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	err = Run(ctx, runtime, f.network, view.read)
	var readings int64
	if scanErr := f.db.Raw(`SELECT count(*) FROM deposit_balance_readings WHERE deposit_wallet_id = ?`, f.deposit).
		Row().Scan(&readings); scanErr != nil {
		t.Fatal(scanErr)
	}
	cut := fmt.Sprintf("did not finish inside half the cycle and the balance reads ran without it (see %q in "+
		"docs/runbooks/lane-backlog-alerts.md)", raiseCutSection)
	if err == nil || !strings.Contains(err.Error(), cut) || view.readCalls != 1 || readings != 2 {
		t.Fatalf("a cycle whose pass was held: %v, %d reads, %d readings recorded; want the pass's cut named with its "+
			"runbook and both assets read and recorded", err, view.readCalls, readings)
	}
	runbook, readErr := os.ReadFile("../../../frontend/docs-site/operate/alerts/deposits.md")
	if readErr != nil || !strings.Contains(string(runbook), "\n## "+raiseCutSection+" {#"+strings.ToLower(raiseCutSection)+"}\n") ||
		!strings.Contains(strings.Join(strings.Fields(string(runbook)), " "), "did not finish inside half the cycle") {
		t.Fatalf("the runbook's %s section does not explain a cut pass (%v)", raiseCutSection, readErr)
	}
}
