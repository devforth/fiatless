package confirmationworker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/depositrecon"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const namingKeyMigration = "112_a_write_to_many_addresses_holds_one_naming_lock_per_asset.up.sql"

// The advisory locks the transaction holds.
func advisoryLocks(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var held int64
	if err := tx.Raw(`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`).
		Row().Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

// As a rewind holds them after following other payments: 1000 locks taken before the follow.
func holdChunkOfLocks(tx *gorm.DB) error {
	return tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('lock-table-test:' || n, 0))
	                  FROM generate_series(1, 1000) AS n`).Error
}

func blockedSessions(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var waiting int64
	if err := db.Raw(`
		SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
		 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return waiting
}

// Until n sessions wait or done returns; its error, if it returned.
func untilBlockedOrDone(t *testing.T, db *gorm.DB, n int64, done <-chan error) (bool, error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			return true, err
		default:
		}
		if blockedSessions(t, db) >= n {
			return false, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("neither %d sessions waited nor the work returned", n)
	return false, nil
}

func migrationFile(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The naming key as version 105 left it, one per address and asset, for a database not yet upgraded.
func restoreAddressNamingKey(t *testing.T, db *gorm.DB) {
	t.Helper()
	text := migrationFile(t, "105_a_payment_written_during_a_decision_names_its_wallet.up.sql")
	start := strings.Index(text, "CREATE FUNCTION public.unrequested_arrival_naming_key(")
	end := strings.Index(text[max(start, 0):], "\n$$;")
	if start < 0 || end < 0 {
		t.Fatal("version 105 defines no naming key")
	}
	mustExec(t, db, strings.Replace(text[start:start+end+len("\n$$;")], "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", 1))
}

// A write paying 2000 customers a token none asked for holds one naming lock, the token's, not one per address.
func TestAWriteHoldsOneNamingLockPerAsset(t *testing.T) {
	f := seedTronUnrequested(t)
	transaction := f.observe(t, 101, f.stranger, f.multiSend(seedTronCustomers(t, f, 2000)))
	if err := runtimeConnection(t, f.db).Transaction(func(tx *gorm.DB) error {
		if err := f.writeIn(tx, transaction); err != nil {
			return err
		}
		if held := advisoryLocks(t, tx); held != 1 {
			t.Errorf("the write holds %d advisory locks, want the token's one naming lock", held)
		}
		return nil
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// 10,000 customers no ANALYZE has seen are paid a token none asked for. The naming finds each effect's wallet and
// deposit wallet by index, whatever the statistics say: the write reads a few dozen rows per customer, where the join
// planned without statistics read every wallet and deposit wallet once per effect (200 million rows, 22 s).
func TestAWriteToCustomersNoAnalyzeHasSeenReadsAFewRowsEach(t *testing.T) {
	f := seedTronUnrequested(t)
	for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	n := dustCount(10000)
	transaction := f.observe(t, 101, f.stranger, f.multiSend(seedTronCustomersUnanalyzed(t, f, n)))
	var read int64
	started := time.Now()
	if err := runtimeConnection(t, f.db).Transaction(func(tx *gorm.DB) error {
		if err := f.writeIn(tx, transaction); err != nil {
			return err
		}
		return tx.Raw(`SELECT COALESCE(sum(seq_tup_read + idx_tup_fetch), 0) FROM pg_stat_xact_user_tables
		                WHERE relname IN ('wallets', 'deposit_wallets')`).Row().Scan(&read)
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Logf("the write of %d payments read %d wallet and deposit wallet rows in %s", n, read,
		time.Since(started).Round(time.Millisecond))
	if read > int64(50*n) {
		t.Fatalf("the write of %d payments read %d wallet and deposit wallet rows, want at most %d", n, read, 50*n)
	}
	if unnamed := f.scalarText(t, `SELECT count(*)::text FROM chain_effects WHERE chain_asset_id = ? AND amount > 0
	                                 AND wallet_id IS NULL`, f.token); unnamed != fmt.Sprint(n) {
		t.Fatalf("%s of the %d unrequested payments are unnamed, want all", unnamed, n)
	}
}

// A TRC-20 multi-send of 1 unit to each of n new customers, written by the live Tron scanner in its runs and
// confirmed, each customer raised an incident. Returns the node, the scanner's run and the payment's hash.
func (f tronUnrequested) multiSendConfirmed(
	t *testing.T, n int,
) (*forkingNode[chaintron.Observation], func() (scan.DrainResult, error), string) {
	t.Helper()
	topics := seedTronCustomers(t, f, n)
	contract, hash := f.contract, fmt.Sprintf("%064x", 0xd057)
	payment := f.multiSend(topics)
	payment.From, payment.FeeSun, payment.Succeeded, payment.TxHash = f.stranger, "0", true, hash
	payment.To = &contract
	node := &forkingNode[chaintron.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chaintron.Observation{payment},
		stamp: func(observation chaintron.Observation, hash string, position uint64) chaintron.Observation {
			observation.BlockHash, observation.BlockNumber = hash, position
			return observation
		},
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	runtime := runtimeConnection(t, f.db)
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(f.blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "tron-live")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[chaintron.Observation](runtime, node, f.decoder, writer, scan.Config{
		Stream: chaintron.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1, Owner: "tron-live",
		Provider: "tron-grpc", LeaseDuration: 90 * time.Second, MaxReorgDepth: 64, ReorgProjector: processor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	// As Tron's runtime runs them: 60 s, 60 steps.
	run := func() (scan.DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return scan.Drain(ctx, scanner, 60)
	}
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chaintron.Stream, 12, 2, run, 0)
	confirmation, err := NewProcessor(runtimeConnection(t, f.db), "tron-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	confirmWithin(t, func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return Drain(ctx, confirmation, f.blockchainID, chaintron.Stream, 200)
	}, 1, func() bool { return postedFor(t, f.db, f.blockchainID, hash).State == "confirmed" })
	if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != int64(n) || raised.Unit != int64(n) {
		t.Fatalf("incidents %+v, want %d open, each holding its 1 unit", raised, n)
	}
	return node, run, hash
}

// A TRC-20 multi-send to 16,000 customers: more naming keys and wallet keys than PostgreSQL's lock table holds for one
// transaction at its defaults (about 14,900 at max_locks_per_transaction 64 and max_connections 100). It is written
// inside a Tron run, its confirmation raises each customer an incident, and a reorg resolves them all, never a halt.
func TestAMultiSendToMoreAddressesThanTheLockTableHoldsIsWrittenConfirmedAndReorged(t *testing.T) {
	f := seedTronUnrequested(t)
	n := dustCount(16000)
	node, run, _ := f.multiSendConfirmed(t, n)
	node.move("b", 16)
	runPast(t, f.db, f.blockchainID, chaintron.Stream, 15, 2, run, 0)
	if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != 0 || raised.Closed != int64(n) {
		t.Fatalf("after the reorg, incidents %+v, want all %d resolved", raised, n)
	}
}

// What the payment door may take for one payment: the console waits 30 s for a review and 60 s for a decision, and past
// 1,000 wallets a decision holds the incidents table, which every network's follows wait for.
const paymentReviewBudget, paymentDecisionBudget = 3 * time.Second, 10 * time.Second

// The payment door deciding one payment to 16,000 customers at once, on statistics older than the payment: it reads
// each address by index whatever they say (they once planned every address against every incident: a 22 s review, a
// 35 s dismissal), and past 1,000 wallet keys it locks the incidents table as a follow does, so it fits PostgreSQL's
// default lock table where a key per wallet ran it out (53200).
func TestOneDecisionOfAPaymentToMoreAddressesThanTheLockTableHoldsFitsIt(t *testing.T) {
	for _, outcome := range []string{ops.ArrivalDismiss, ops.ArrivalAccept} {
		t.Run(outcome, func(t *testing.T) {
			f := seedTronUnrequested(t)
			// Analyzed with the customers (seedTronCustomers), never after the payment.
			for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets",
				"chain_effects", "chain_events", "chain_transactions", "unrequested_arrival_incidents",
				"unrequested_arrival_dismissals"} {
				mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			n := dustCount(16000)
			_, _, hash := f.multiSendConfirmed(t, n)
			var payment uuid.UUID
			if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
				f.blockchainID, hash).Row().Scan(&payment); err != nil {
				t.Fatalf("find the payment: %v", err)
			}
			if outcome == ops.ArrivalAccept {
				mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed',
				                    history_sync_completed_at = now() WHERE external_id LIKE 'many-%'`)
			}
			door := runtimeConnection(t, f.db)
			// Each call inside its budget, or cancelled at it.
			review, cancel := context.WithTimeout(context.Background(), paymentReviewBudget)
			defer cancel()
			started := time.Now()
			reviewed, err := ops.ReviewPaymentArrivals(review, door, payment)
			if err != nil || len(reviewed) != 1 || reviewed[0].Incidents != n {
				t.Fatalf("review within %s = %+v, %v; want one asset holding %d incidents", paymentReviewBudget,
					reviewed, err, n)
			}
			t.Logf("%d incidents reviewed in %s", n, time.Since(started))
			decision, cancel := context.WithTimeout(context.Background(), paymentDecisionBudget)
			defer cancel()
			started = time.Now()
			resolved, decided, err := ops.ResolvePaymentArrivals(decision, door, ops.ResolvePaymentArrivalsRequest{
				TransactionID: payment, ChainAssetID: f.token, Outcome: outcome,
				ExpectedIncidents: reviewed[0].Incidents, ExpectedAmount: reviewed[0].Amount, Review: reviewed[0].Review,
				Operator: "operator:alice", Reason: "an airdrop nobody asked for"})
			if err != nil || !decided || resolved.Incidents != n {
				t.Fatalf("one %s of %d incidents within %s = %+v, %v, %v", outcome, n, paymentDecisionBudget, resolved,
					decided, err)
			}
			t.Logf("%d incidents decided (%s) in one call in %s", n, outcome, time.Since(started))
			if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != 0 || raised.Closed != int64(n) {
				t.Fatalf("incidents %+v, want all %d closed", raised, n)
			}
		})
	}
}

// A dismissal holding its incident when a follow past the chunk starts: the follow waits for it on the incidents table,
// then counts the dismissal and opens nothing for the money it covers.
func TestAFollowPastTheChunkWaitsForADismissalHoldingItsIncident(t *testing.T) {
	f := seedTronUnrequested(t)
	f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))
	incident, amount, review := f.look(t, "t1")
	// The door stops after it locks the incident, before its dismissal is written.
	blocker := f.db.Begin()
	t.Cleanup(func() { blocker.Rollback() })
	mustExec(t, blocker, `LOCK TABLE unrequested_arrival_dismissals IN SHARE MODE`)
	door, dismissed := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		_, _, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: ops.ArrivalDismiss, ExpectedAmount: amount, Review: review,
			Operator: "operator:alice", Reason: "not ours to credit"})
		dismissed <- err
	}()
	waitForBlockedSession(t, f.db)
	follower, followed := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		followed <- follower.Transaction(func(tx *gorm.DB) error {
			if err := holdChunkOfLocks(tx); err != nil {
				return err
			}
			return depositrecon.FollowArrivals(tx, depositrecon.Pair{DepositWalletID: f.customers["t1"],
				ChainAssetID: f.native})
		})
	}()
	if done, err := untilBlockedOrDone(t, f.db, 2, followed); done {
		t.Fatalf("the follow returned (%v) while the dismissal held its incident", err)
	}
	if err := blocker.Commit().Error; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the dismissal", dismissed)
	waitFor(t, "the follow", followed)
	if got, want := f.incidents(t), []string{"customer-t1 trx 2 dismissed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q: the follow counted money the dismissal covered", got, want)
	}
}

// A confirmation held open, following its wallet by the wallet's key: a follow past the chunk waits for it on the
// incidents table and counts both payments.
func TestAFollowPastTheChunkWaitsForAConfirmationAndCountsIt(t *testing.T) {
	f := seedEnabledAfterPayment(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	processor, err := NewProcessor(held, "confirmation-before-the-follow")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the second payment: %v", err)
	}
	follower, followed := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		followed <- follower.Transaction(func(tx *gorm.DB) error {
			if err := holdChunkOfLocks(tx); err != nil {
				return err
			}
			return depositrecon.FollowArrivals(tx, depositrecon.Pair{DepositWalletID: f.depositC, ChainAssetID: f.second})
		})
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the confirmation: %v", err)
	}
	waitFor(t, "the follow", followed)
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// A confirmation past the chunk follows on the incidents table: the pass, by the wallet's key, waits for it and counts
// both payments.
func TestThePassWaitsForAConfirmationPastTheChunkAndCountsIt(t *testing.T) {
	f := seedEnabledAfterPayment(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := holdChunkOfLocks(held); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(held, "confirmation-past-the-chunk")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the second payment: %v", err)
	}
	if keys := advisoryLocks(t, held); keys != 1000 {
		t.Fatalf("premise: the confirmation holds %d advisory locks, want the 1000 it held before its follow", keys)
	}
	pass, raised := runtimeConnection(t, f.db), make(chan error, 1)
	go func() { raised <- depositrecon.RaiseArrivals(context.Background(), pass, f.blockchainID) }()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the confirmation: %v", err)
	}
	waitFor(t, "the pass", raised)
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// The upgrade to one naming key per asset waits for a decision holding an address's old key, so a payment written
// meanwhile still waits for that decision and names the wallet, as before the upgrade.
func TestTheNamingKeyUpgradeWaitsForADecisionInFlight(t *testing.T) {
	f := seedTronUnrequested(t)
	f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))
	restoreAddressNamingKey(t, f.db)
	t1 := f.addresses["t1"]
	transaction := f.observe(t, 101, t1, trxTransfer(f.stranger, "4000000"))

	// What an accept does first: read its incident, take the coin's naming key at T1, request the coin.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	mustExec(t, held, `SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ?`, f.customers["t1"])
	mustExec(t, held, `SELECT pg_advisory_xact_lock(unrequested_arrival_naming_key(?, ?))`, f.customers["t1"], f.native)
	mustExec(t, held, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, f.customers["t1"], f.blockchainID, f.native)

	upgraded := make(chan error, 1)
	go func() { upgraded <- f.db.Exec(migrationFile(t, namingKeyMigration)).Error }()
	upgradeDone, upgradeErr := untilBlockedOrDone(t, f.db, 1, upgraded)
	waiting := int64(2)
	if upgradeDone {
		waiting = 1
	}
	writer, written := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		written <- writer.Transaction(func(tx *gorm.DB) error { return f.writeIn(tx, transaction) })
	}()
	// The write must have read the request, waiting or not, before it commits.
	if done, err := untilBlockedOrDone(t, f.db, waiting, written); done {
		written <- err
	}
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the request: %v", err)
	}
	waitFor(t, "the write", written)
	if !upgradeDone {
		upgradeErr = <-upgraded
	}
	if upgradeErr != nil {
		t.Fatalf("the upgrade: %v", upgradeErr)
	}
	if named := f.scalarText(t, `
		SELECT count(*)::text FROM chain_effects WHERE address = ? AND chain_asset_id = ? AND amount < 0
		   AND wallet_id = ?`, t1, f.native, f.wallets["t1"]); named != "1" {
		t.Fatalf("%s of the spend's effects at T1 name T1's wallet, want its one: the write did not wait", named)
	}
	if key := f.scalarText(t, `SELECT (unrequested_arrival_naming_key(?, ?)
	                                     = hashtextextended('fiatless:unrequested_arrival_naming:' || ?::text, 0))::text`,
		f.customers["t1"], f.native, f.native); key != "true" {
		t.Fatal("after the upgrade the naming key is not the asset's")
	}
}

// The upgrade waits for a payment write still holding an address's old key, so no decision takes the new one beside it.
func TestTheNamingKeyUpgradeWaitsForAWriteInFlight(t *testing.T) {
	f := seedTronUnrequested(t)
	restoreAddressNamingKey(t, f.db)
	writing := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { writing.Rollback() })
	if err := f.writeIn(writing, f.observe(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))); err != nil {
		t.Fatalf("write: %v", err)
	}
	if keys := advisoryLocks(t, writing); keys != 1 {
		t.Fatalf("premise: the write holds %d advisory locks, want T1's naming key", keys)
	}
	upgraded := make(chan error, 1)
	go func() { upgraded <- f.db.Exec(migrationFile(t, namingKeyMigration)).Error }()
	if done, err := untilBlockedOrDone(t, f.db, 1, upgraded); done {
		t.Fatalf("the upgrade returned (%v) while a write held the old key", err)
	}
	if err := writing.Commit().Error; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upgrade", upgraded)
}

// One TRC-20 multi-send of the token paying each topic's address 1 unit, from a contract call.
func (f tronUnrequested) multiSend(topics []string) chaintron.Observation {
	logs := make([]chaintron.LogObservation, len(topics))
	for index, topic := range topics {
		logs[index] = chaintron.LogObservation{ContractAddress: f.contract, LogIndex: uint64(index),
			Data: fmt.Sprintf("0x%064x", 1), Topics: []string{chaintron.TRC20TransferTopic, f.strangerTopic, topic}}
	}
	contract := f.contract
	return chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart, To: &contract, ValueSun: "0",
		Logs: logs}
}
