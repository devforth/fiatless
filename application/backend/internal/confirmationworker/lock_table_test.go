package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// More customers than PostgreSQL's lock table holds for one transaction at its defaults: 14,912 on 18 at
// max_locks_per_transaction 64, 17,408 on 19 at 128, both at max_connections 100.
const moreThanTheLockTable = 20000

// Fails unless n exceeds the locks one transaction takes on db's server before its table is full (SQLSTATE 53200).
func requireMoreThanTheLockTable(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	var holds int
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`CREATE OR REPLACE FUNCTION pg_temp.lock_table_holds() RETURNS integer LANGUAGE plpgsql AS $$
			DECLARE taken integer := 0;
			BEGIN
			    LOOP
			        PERFORM pg_advisory_xact_lock(hashtextextended('lock-table-holds:' || taken, 0));
			        taken := taken + 1;
			    END LOOP;
			EXCEPTION WHEN out_of_memory THEN RETURN taken;
			END $$`).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT pg_temp.lock_table_holds()`).Row().Scan(&holds)
	}); err != nil {
		t.Fatalf("fill the lock table: %v", err)
	}
	if n <= holds {
		t.Fatalf("premise: one transaction holds %d locks on this server, want fewer than the %d customers", holds, n)
	}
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
	t.Parallel()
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
	testutil.Budget(t)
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

// payments TRC-20 multi-sends, each of 1 unit to each of the same n new customers, written by the live Tron scanner in
// its runs and confirmed in one Tron confirmation run, each customer raised an incident. Returns the node, the scanner's
// run and the payments' hashes.
func (f tronUnrequested) multiSendConfirmed(
	t *testing.T, n, payments int,
) (*forkingNode[chaintron.Observation], func() (scan.DrainResult, error), []string) {
	t.Helper()
	return f.multiSendConfirmedIn(t, n, payments, 1)
}

// multiSendConfirmed with up to runs confirmation runs.
func (f tronUnrequested) multiSendConfirmedIn(
	t *testing.T, n, payments, runs int,
) (*forkingNode[chaintron.Observation], func() (scan.DrainResult, error), []string) {
	t.Helper()
	topics := seedTronCustomers(t, f, n)
	contract := f.contract
	var payload []chaintron.Observation
	var hashes []string
	for index := range payments {
		payment, hash := f.multiSend(topics), fmt.Sprintf("%064x", 0xd057+index)
		payment.From, payment.FeeSun, payment.Succeeded, payment.TxHash = f.stranger, "0", true, hash
		payment.To, payment.TransactionIndex = &contract, uint64(index)
		payload, hashes = append(payload, payment), append(hashes, hash)
	}
	node := &forkingNode[chaintron.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: payload,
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
	scanner, err := scan.NewScanner[chaintron.Observation](runtime, scan.Envelopes[chaintron.Observation](node), f.decoder, writer, scan.Config{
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
	}, runs, func() bool {
		return !slices.ContainsFunc(hashes, func(hash string) bool {
			return postedFor(t, f.db, f.blockchainID, hash).State != "confirmed"
		})
	})
	if holding := f.scalarText(t, `SELECT count(*)::text FROM unrequested_arrival_incidents
	                                 WHERE chain_asset_id = ? AND status = 'open' AND amount = ? * 0.000001`,
		f.token, payments); holding != fmt.Sprint(n) {
		t.Fatalf("%s incidents hold %d units, want all %d", holding, payments, n)
	}
	return node, run, hashes
}

// A TRC-20 multi-send to more customers than PostgreSQL's lock table holds for one transaction at its defaults, so more
// naming keys and wallet keys. It is written inside a Tron run, its confirmation raises each customer an incident, and
// a reorg resolves them all, never a halt.
func TestAMultiSendToMoreAddressesThanTheLockTableHoldsIsWrittenConfirmedAndReorged(t *testing.T) {
	testutil.Budget(t)
	// The default lock table, which a server shared by several suites does not have.
	testutil.StartOwnPostgres(t)
	f := seedTronUnrequested(t)
	n := dustCount(moreThanTheLockTable)
	if !raceDetector {
		requireMoreThanTheLockTable(t, f.db, n)
	}
	node, run, _ := f.multiSendConfirmed(t, n, 1)
	node.move("b", 16)
	runPast(t, f.db, f.blockchainID, chaintron.Stream, 15, 2, run, 0)
	if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != 0 || raised.Closed != int64(n) {
		t.Fatalf("after the reorg, incidents %+v, want all %d resolved", raised, n)
	}
}

// What the payment door may take for one payment: the console waits 30 s for a review and 60 s for a decision, and past
// 1,000 wallets a decision holds the incidents table, which every network's follows wait for.
const paymentReviewBudget, paymentDecisionBudget = 3 * time.Second, 10 * time.Second

// The runbook's query that starts at marker, through its semicolon.
func runbookQuery(t *testing.T, marker string) string {
	t.Helper()
	runbook, err := os.ReadFile("../../../../docs/runbooks/lane-backlog-alerts.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), marker)
	query, _, found := strings.Cut(string(runbook)[max(start, 0):], ";\n")
	if start < 0 || !found {
		t.Fatalf("the runbook has no query starting %q", marker)
	}
	return query
}

// The payment door deciding one payment to more customers than PostgreSQL's default lock table holds, or one of two
// payments to 10,000, on statistics older than the payments: it reads each address and the payments that paid it by
// index whatever they say, and past 1,000 wallet keys it locks the incidents table as a follow does, so it fits that
// table (53200). The runbook's queries that find the payment and list the oldest incidents fit the door's budgets on
// the same statistics.
func TestOneDecisionOfAPaymentToMoreAddressesThanTheLockTableHoldsFitsIt(t *testing.T) {
	testutil.Budget(t)
	testutil.StartOwnPostgres(t)
	for _, c := range []struct {
		outcome             string
		payments, addresses int
	}{
		{ops.ArrivalDismiss, 1, moreThanTheLockTable}, {ops.ArrivalAccept, 1, moreThanTheLockTable},
		{ops.ArrivalAccept, 2, 10000},
	} {
		t.Run(fmt.Sprintf("%s of %d payments to %d addresses", c.outcome, c.payments, c.addresses), func(t *testing.T) {
			f := seedTronUnrequested(t)
			// Analyzed with the customers (seedTronCustomers), never after the payment.
			for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets",
				"chain_effects", "chain_events", "chain_transactions", "unrequested_arrival_incidents",
				"unrequested_arrival_dismissals", "chain_runtime_identities"} {
				mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			n := dustCount(c.addresses)
			if c.addresses == moreThanTheLockTable && !raceDetector {
				requireMoreThanTheLockTable(t, f.db, n)
			}
			_, _, hashes := f.multiSendConfirmed(t, n, c.payments)
			var payment uuid.UUID
			if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
				f.blockchainID, hashes[0]).Row().Scan(&payment); err != nil {
				t.Fatalf("find the payment: %v", err)
			}
			found, cancel := context.WithTimeout(context.Background(), paymentReviewBudget)
			defer cancel()
			type paid struct {
				Incidents int `gorm:"column:incidents"`
			}
			var behind []paid
			if err := f.db.WithContext(found).Raw(runbookQuery(t, "-- The payments behind the open incidents")).
				Scan(&behind).Error; err != nil || len(behind) != c.payments ||
				slices.ContainsFunc(behind, func(payment paid) bool { return payment.Incidents != n }) {
				t.Fatalf("the runbook's payments within %s = %+v, %v; want %d, each behind %d incidents",
					paymentReviewBudget, behind, err, c.payments, n)
			}
			// Each row's review reads every payment at its address whole, so the listing gets a decision's budget.
			listed, cancel := context.WithTimeout(context.Background(), paymentDecisionBudget)
			defer cancel()
			var oldest []struct {
				Review string `gorm:"column:review"`
			}
			if err := f.db.WithContext(listed).Raw(runbookQuery(t, "-- The 20 oldest open incidents")).
				Scan(&oldest).Error; err != nil || len(oldest) != min(20, n) {
				t.Fatalf("the runbook's oldest incidents within %s = %d rows, %v", paymentDecisionBudget, len(oldest), err)
			}
			if c.outcome == ops.ArrivalAccept {
				mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed',
				                    history_sync_completed_at = now() WHERE external_id LIKE 'many-%'`)
			}
			door := runtimeConnection(t, f.db)
			// Each call inside its budget, or cancelled at it.
			review, cancel := context.WithTimeout(context.Background(), paymentReviewBudget)
			defer cancel()
			started := time.Now()
			reviewed, err := ops.ReviewPaymentArrivals(review, door, payment)
			if err != nil || len(reviewed.Arrivals) != 1 || reviewed.Arrivals[0].Incidents != n {
				t.Fatalf("review within %s = %+v, %v; want one asset holding %d incidents", paymentReviewBudget,
					reviewed, err, n)
			}
			t.Logf("%d incidents reviewed in %s", n, time.Since(started))
			decision, cancel := context.WithTimeout(context.Background(), paymentDecisionBudget)
			defer cancel()
			started = time.Now()
			resolved, decided, err := ops.ResolvePaymentArrivals(decision, door, ops.ResolvePaymentArrivalsRequest{
				TransactionID: payment, ChainAssetID: f.token, Outcome: c.outcome,
				ExpectedIncidents: reviewed.Arrivals[0].Incidents, ExpectedAmount: reviewed.Arrivals[0].Amount, Review: reviewed.Arrivals[0].Review,
				Operator: "operator:alice", Reason: "an airdrop nobody asked for"})
			if err != nil || !decided || resolved.Incidents != n ||
				(c.outcome == ops.ArrivalAccept && resolved.Transactions != c.payments) {
				t.Fatalf("one %s of %d incidents within %s = %+v, %v, %v", c.outcome, n, paymentDecisionBudget, resolved,
					decided, err)
			}
			t.Logf("%d incidents decided (%s) in one call in %s", n, c.outcome, time.Since(started))
			if raised := unitIncidents(t, f.db, f.blockchainID, f.token); raised.Open != 0 || raised.Closed != int64(n) {
				t.Fatalf("incidents %+v, want all %d closed", raised, n)
			}
		})
	}
}

// Five payments to the same 10,000 customers, accepted at once on statistics older than the payments: one Tron run
// posts every credit once, reading each transaction's events first, not every deposit wallet against the network's.
func TestAnAcceptOfFivePaymentsToTenThousandAddressesPostsInsideTheRuns(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	// Analyzed with the customers (seedTronCustomers), never after the payments.
	for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets",
		"chain_effects", "chain_events", "chain_transactions", "unrequested_arrival_incidents",
		"unrequested_arrival_dismissals", "project_asset_postings", "project_chain_transaction_roles",
		"chain_runtime_identities"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	n, payments := dustCount(10000), 5
	_, _, hashes := f.multiSendConfirmed(t, n, payments)
	var payment uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, hashes[0]).Row().Scan(&payment); err != nil {
		t.Fatalf("find the payment: %v", err)
	}
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE external_id LIKE 'many-%'`)
	door := runtimeConnection(t, f.db)
	// What the console waits; the door's own budgets are pinned above.
	review, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reviewed, err := ops.ReviewPaymentArrivals(review, door, payment)
	if err != nil || len(reviewed.Arrivals) != 1 || reviewed.Arrivals[0].Incidents != n || reviewed.Arrivals[0].Shared != n {
		t.Fatalf("review = %+v, %v; want %d incidents, each sharing the other payments", reviewed, err, n)
	}
	decision, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	resolved, decided, err := ops.ResolvePaymentArrivals(decision, door, ops.ResolvePaymentArrivalsRequest{
		TransactionID: payment, ChainAssetID: f.token, Outcome: ops.ArrivalAccept,
		ExpectedIncidents: reviewed.Arrivals[0].Incidents, ExpectedAmount: reviewed.Arrivals[0].Amount, Review: reviewed.Arrivals[0].Review,
		Operator: "operator:alice", Reason: "an airdrop nobody asked for"})
	if err != nil || !decided || resolved.Incidents != n || resolved.Transactions != payments {
		t.Fatalf("the accept = %+v, %v, %v; want %d incidents across %d payments", resolved, decided, err, n,
			payments)
	}
	confirmation, err := NewProcessor(runtimeConnection(t, f.db), "tron-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	posted := func() string {
		return f.scalarText(t, `SELECT count(*) || ' credits of ' || count(DISTINCT posting.chain_effect_id)
		                          FROM project_asset_postings AS posting WHERE posting.chain_asset_id = ?`, f.token)
	}
	// As Tron's runtime runs them: 60 s, 200 transactions; a run cut at its lease is an error.
	confirmWithin(t, func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return Drain(ctx, confirmation, f.blockchainID, chaintron.Stream, 200)
	}, 1, func() bool { return posted() == fmt.Sprintf("%d credits of %d", n*payments, n*payments) })
	confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: payment}, "transaction.confirmed")
	if len(confirmed) != 1 || len(confirmed[0].Credits) != n {
		t.Fatalf("transaction.confirmed = %d events, want one naming the %d customers", len(confirmed), n)
	}
	// Idle, the late work reads only its queue: the five payments queued again, as a later link queues them, are read
	// inside an EVM run's 4 s on the same statistics, and nothing posts twice.
	drained := func() bool {
		var queued int64
		if err := f.db.Raw(`SELECT count(*) FROM late_work_transactions WHERE blockchain_id = ?`, f.blockchainID).
			Row().Scan(&queued); err != nil {
			t.Fatalf("count the late work queue: %v", err)
		}
		return queued == 0
	}
	idle := func(budget time.Duration) func() (DrainResult, error) {
		return func() (DrainResult, error) {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			return Drain(ctx, confirmation, f.blockchainID, chaintron.Stream, 200)
		}
	}
	confirmWithin(t, idle(60*time.Second), 2, drained)
	mustExec(t, f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
	                    SELECT id, blockchain_id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash IN ?
	                    ON CONFLICT DO NOTHING`, f.blockchainID, hashes)
	confirmWithin(t, idle(4*time.Second), 1, drained)
	if got, want := posted(), fmt.Sprintf("%d credits of %d", n*payments, n*payments); got != want {
		t.Fatalf("after the idle tail re-read the payments: %s, want %s", got, want)
	}
}

// Ten payments to the same 10,000 customers confirm in one Tron run on statistics older than the payments: each follow
// reads every address's credits by index, not every credit against every address.
func TestTenPaymentsToTheSameTenThousandAddressesConfirmInOneRun(t *testing.T) {
	testutil.Budget(t)
	f := seedTronUnrequested(t)
	// Analyzed with the customers (seedTronCustomers), never after the payments.
	for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets",
		"chain_effects", "chain_events", "chain_transactions", "unrequested_arrival_incidents",
		"unrequested_arrival_dismissals", "chain_runtime_identities"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.multiSendConfirmed(t, dustCount(10000), 10)
}

// count effects of the token at a stranger's address in a confirmed transaction of its own: the token's history at
// addresses that are not ours, as a popular token's grows.
func (f tronUnrequested) tokenHistory(t *testing.T, like uuid.UUID, count int) {
	t.Helper()
	history, event := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, confirmation_calculated_at, scanner_stale, sender_address, succeeded, created_at, updated_at)
		SELECT ?, blockchain_id, ?, inclusion_block_id, inclusion_position, inclusion_block_hash, 'confirmed',
		       effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
		       current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
		       confirmed_at, confirmation_calculated_at, false, sender_address, succeeded, created_at, updated_at
		  FROM chain_transactions WHERE id = ?`, history, fmt.Sprintf("%064x", 0x4157), like)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, block_id, block_position, block_hash, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time)
		SELECT ?, blockchain_id, ?, block_id, block_position, block_hash, 'history:' || ?::text, 'history:' || ?::text,
		       event_kind, source, status, finality, allowlist_revision, event_time
		  FROM chain_events WHERE chain_transaction_id = ? LIMIT 1`, event, history, event, event, like)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, ?, 'history:' || i, i, ?, ?, 0.000001, '1', 'balance_delta'
		  FROM generate_series(1, ?) AS i`, f.blockchainID, event, f.token, f.stranger, count)
}

// What the transaction has read of the effects and events so far, plus the backend's earlier reads not yet flushed to
// the shared stats: measure from a baseline taken in the same transaction.
func effectAndEventReads(t *testing.T, tx *gorm.DB) (int64, int64) {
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

// Twenty payments to the same 10,000 customers, on statistics older than them, beside a popular token's history at
// addresses that are not ours: the runbook's listing, a follow of every address, the console's review (30 s) and its
// accept (60 s) hold, and each reads only the addresses and the payments: each payment's own spends from its events
// once, not the token's history once per payment; each credit's event and payment by key, not every credit against
// every payment; and the naming reads each address's movements by index, not the token's whole history.
func TestTwentyPaymentsToTheSameTenThousandAddressesAreDecidedInsideTheConsole(t *testing.T) {
	testutil.Budget(t)
	// 1.8 million rows: a server of its own, never a shared server's memory.
	testutil.StartOwnPostgres(t)
	f := seedTronUnrequested(t)
	// Analyzed with the customers (seedTronCustomers), never after the payments.
	for _, table := range []string{"wallets", "wallet_meta", "deposit_wallets", "deposit_wallet_requested_assets",
		"chain_effects", "chain_events", "chain_transactions", "unrequested_arrival_incidents",
		"unrequested_arrival_dismissals", "project_asset_postings", "project_chain_transaction_roles",
		"chain_runtime_identities"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	n, payments := dustCount(10000), 20
	// Ten confirm in one run (pinned above); twenty take one run on a 16-core host; two leave a 4-core runner room.
	_, _, hashes := f.multiSendConfirmedIn(t, n, payments, 2)
	var payment uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, hashes[0]).Row().Scan(&payment); err != nil {
		t.Fatalf("find the payment: %v", err)
	}
	history := 5 * n * payments
	f.tokenHistory(t, payment, history)
	arrivals := int64(n * payments)

	// Each row's review reads every payment at its address whole; twenty of them get the console's decision wait.
	listed, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	started := time.Now()
	var oldest []struct {
		Review string `gorm:"column:review"`
	}
	if err := f.db.WithContext(listed).Raw(runbookQuery(t, "-- The 20 oldest open incidents")).
		Scan(&oldest).Error; err != nil || len(oldest) != min(20, n) {
		t.Fatalf("the runbook's oldest incidents = %d rows, %v", len(oldest), err)
	}
	t.Logf("the runbook listed the 20 oldest incidents in %s", time.Since(started))

	door := runtimeConnection(t, f.db)
	// A follow of every address, as each confirmation runs it, recounts all the arrivals there: each credit's event and
	// payment by key, not every credit against every payment. Planned generic, as a cached statement may be once its
	// arrays' sizes stop counting.
	var pairs []depositrecon.Pair
	if err := f.db.Raw(`SELECT deposit_wallet_id, chain_asset_id FROM unrequested_arrival_incidents
	                     WHERE chain_asset_id = ? AND status = 'open'`, f.token).Scan(&pairs).Error; err != nil {
		t.Fatal(err)
	}
	errRolledBack := errors.New("rolled back")
	if err := door.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL plan_cache_mode = force_generic_plan`).Error; err != nil {
			return err
		}
		effectsBefore, eventsBefore := effectAndEventReads(t, tx)
		started := time.Now()
		if err := depositrecon.FollowArrivals(tx, pairs...); err != nil {
			return err
		}
		effects, events := effectAndEventReads(t, tx)
		effects, events = effects-effectsBefore, events-eventsBefore
		t.Logf("a follow of %d addresses took %s, reading %d effects and %d events", len(pairs), time.Since(started),
			effects, events)
		if events > 3*arrivals {
			t.Errorf("the follow read %d events for %d arrivals, want at most %d", events, arrivals, 3*arrivals)
		}
		return errRolledBack
	}); !errors.Is(err, errRolledBack) {
		t.Fatalf("follow every address: %v", err)
	}

	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE external_id LIKE 'many-%'`)
	var reviewed ops.PaymentReview
	if err := door.Transaction(func(tx *gorm.DB) error {
		review, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		effectsBefore, eventsBefore := effectAndEventReads(t, tx)
		started := time.Now()
		var err error
		if reviewed, err = ops.ReviewPaymentArrivals(review, tx, payment); err != nil {
			return err
		}
		effects, events := effectAndEventReads(t, tx)
		effects, events = effects-effectsBefore, events-eventsBefore
		t.Logf("%d incidents of %d payments reviewed in %s, reading %d effects and %d events", n, payments,
			time.Since(started), effects, events)
		// Each payment's own-spend verdict is read by key; asking the token's history once per payment read over 100.
		if effects > 4*arrivals || events > 3*arrivals {
			t.Errorf("the review read %d effects and %d events for %d arrivals, want at most %d and %d", effects,
				events, arrivals, 4*arrivals, 3*arrivals)
		}
		return nil
	}); err != nil || len(reviewed.Arrivals) != 1 || reviewed.Arrivals[0].Incidents != n || reviewed.Arrivals[0].Shared != n {
		t.Fatalf("review = %+v, %v; want %d incidents, each sharing the other payments", reviewed, err, n)
	}
	// The naming statement as the door sends it, kept to be planned again below.
	var naming struct {
		sql  string
		vars []any
	}
	capture := func(db *gorm.DB) {
		if text := db.Statement.SQL.String(); strings.Contains(text, "SET wallet_id = chosen.wallet_id") {
			naming.sql, naming.vars = text, slices.Clone(db.Statement.Vars)
		}
	}
	if err := door.Callback().Row().After("gorm:row").Register("capture-naming", capture); err != nil {
		t.Fatal(err)
	}
	decision, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	started = time.Now()
	resolved, decided, err := ops.ResolvePaymentArrivals(decision, door, ops.ResolvePaymentArrivalsRequest{
		TransactionID: payment, ChainAssetID: f.token, Outcome: ops.ArrivalAccept,
		ExpectedIncidents: reviewed.Arrivals[0].Incidents, ExpectedAmount: reviewed.Arrivals[0].Amount, Review: reviewed.Arrivals[0].Review,
		Operator: "operator:alice", Reason: "an airdrop nobody asked for"})
	if err != nil || !decided || resolved.Incidents != n || resolved.Transactions != payments {
		t.Fatalf("the accept = %+v, %v, %v; want %d incidents across %d payments", resolved, decided, err, n,
			payments)
	}
	t.Logf("%d incidents of %d payments accepted in %s", n, payments, time.Since(started))
	// Planned with the same arguments: the token's index is read by each address, never by the token alone.
	if naming.sql == "" {
		t.Fatal("the accept sent no naming statement")
	}
	plain, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	if err := plain.QueryRow("EXPLAIN (FORMAT JSON) "+naming.sql, naming.vars...).Scan(&plan); err != nil {
		t.Fatalf("plan the naming statement: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
		t.Fatal(err)
	}
	reads := 0
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node["Index Name"] == "idx_chain_effects_asset_address" {
			reads++
			if cond, _ := node["Index Cond"].(string); !strings.Contains(cond, "address = ") {
				t.Errorf("the naming reads the token's index by %q, its whole history:\n%s", cond, plan)
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(nodes[0]["Plan"].(map[string]any))
	if reads == 0 {
		t.Fatalf("the naming plan reads no address's movements; the check would pass vacuously:\n%s", plan)
	}
}

// A dismissal holding its incident when a follow past the chunk starts: the follow waits for it on the incidents table,
// then counts the dismissal and opens nothing for the money it covers.
func TestAFollowPastTheChunkWaitsForADismissalHoldingItsIncident(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
